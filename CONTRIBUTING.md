# Working on the controller

A mistake here can switch off a healthy server or damage a volume. Where a
situation is unclear, the code does nothing and tells a person.

## Where things go

- `internal/fence` holds every rule about when to act. It does no input or output,
  imports no Kubernetes package and never reads the clock: the time is part of its
  input. A rule that ends up anywhere else cannot be tested with the others.
- `internal/power` holds the ways to look at a server and to stop it. A new one
  implements `Backend`; `Memory` is the plain example to copy. No backend gets a
  way to switch a server on.
- `internal/controller` translates the cluster for `internal/fence` and carries out
  its decisions. It decides nothing itself. What it writes is first decided once more
  on live data, because its cache can be behind.
- `internal/firewall` holds every rule about which ports are opened, under the same
  conditions as `internal/fence`. `internal/cloudfirewall` reads and changes Contabo's
  firewalls. It gets no way to take a server off a firewall or to delete one: a server
  on no firewall is open on every port.
- `internal/app` holds what belongs to the program: flags, the election, the start.
  A power backend for tests is a file there with a build tag, whose `init` replaces
  `newBackend`. Releases are built without tags.
- `internal/contabo` is the client. `api.gen.go` is generated; a further operation
  is named in `api/oapi-codegen.yaml`, followed by `make generate`. Leave out what
  orders, cancels or reinstalls.
- `internal/fakeapi` is the stand-in for Contabo. It must not import Go's `testing`,
  because `internal/tools/fakecontabo` runs it as a program; what tests need is in `fakeapitest`.
  It checks every request and every one of its own answers against Contabo's description.

## Rules for the decision

- The same input gives the same decision. What has to be remembered is an annotation
  on the Node, because the next step may be taken by another copy. The one exception is
  when a cordon or a pause was taken away (`fence.Marks`): Kubernetes does not record that, and a
  copy that takes over in the minutes after does not know it. This was accepted and is in docs/lost-nodes.md.
- A decision's annotations are written before its action, and the action is not done
  when that write fails.
- The taint is set only after two readings of `stopped` that began after the last
  stop. Annotations are no proof: a kubelet can edit those of its own Node.
- A new action that changes something must be held back in a dry run.
  `TestDryRunInEveryState` names the actions it has seen; add the new one.

## Rules for the firewall

- It is less important than a lost node. Nothing in it may end the process, fail
  `/healthz`, give up leadership, or share a login, a client or a lock with the part that
  stops servers. `TestFenceWhileTheFirewallPartIsBroken` shows that a fence goes through
  whatever is wrong there.
- A mistake in its section of the configuration switches it off and nothing else, and
  never ends a dry run. A new entry gets a case in `TestMistakesInTheFirewallSection`.
- A server is put on the controller's firewall, or that firewall switched on, only while
  another active firewall holds the server with its rules in effect. Otherwise it would lose every port
  that no Service asks for.
- "No list" and "an empty list" are different things. Only a complete list from
  Kubernetes and from Contabo may close a port.
- Every step begins with a new reading of both, and does one thing.
- `TestNeverUnsafeUnderRandomChanges` checks these rules after every step and names the seed.

## Rules for a power backend

`Status` returns `PowerStopped` for a complete answer that names the expected id and
address, and for nothing else. Every failure is a state of its own, not an error a
caller could overlook.

No text a backend returns may contain the login or a token: it goes into logs and
events.

## Rights and leadership

- A new call to Kubernetes needs its right in the chart (`templates/rbac.yaml`) and in
  `TestChartRights`. The program's tests run with the chart's rights only.
- Which server belongs to a node comes from the configuration, never from the Node.
- A call to Contabo has to end before another copy may lead: the lease duration minus
  the renew deadline minus one retry period. `internal/app` checks this at the start.
- The regular reading of all servers (`ServerCheck`) has a client of its own and only
  reports. Sharing the client would make a stop wait for the check's login, and counting
  its failures would make a leader give up in a healthy cluster.
- What the controller keeps in memory is lost with leadership, so it can never be the
  only place for something the next copy has to know. One exception was accepted: when a
  cordon or a pause was taken away (`fence.Marks`), because Kubernetes does not record it.

## Calling Contabo

- Every method of the client returns an error for any answer that is not a success.
- A `POST` is never repeated after a gateway error or a lost connection, only on 429:
  Contabo may already have acted.
- Leave `XRequestId` empty in the parameters; the client fills it in.
- Where the real API answers differently from its description, add a line to
  `api/corrections.go`, run `make generate`, and make the stand-in answer the same way.

## Tests

No test may call Contabo. `internal/fence` is tested by playing scenarios in a
simulated cluster (`world_test.go`), which does what each decision says and asks
again. A new rule needs a scenario that fails without it: take the rule out once and
see the test fail.

The stand-in has two API users: `FirewallUser` may only change firewalls, and `APIUser`
everything else. So a test fails when one part uses the other's login.

`internal/controller` and `internal/app` are tested against a real API server without
nodes (`internal/kubetest`): a test creates pods and attachments and removes them as
Kubernetes would. The first uses a clock the test moves; the second starts the
finished program and takes about five minutes.

`TestNeverUnsafeUnderRandomFaults` plays random faults and names the seed when
something unsafe happens.

`make e2e` loses the nodes of a real Kubernetes in local containers. It is the only
place where Kubernetes itself moves a pod and its volume, and it installs the image and
the chart as they are released. Nothing of it may get into the image: what stops a
container is in the test, behind the stand-in, and the program only knows an address.
Run it when the decision, the taint, the chart or the minor version of Kubernetes
changes. Every case also has to show that it could fail: a node that is left alone is
fenced at the end, once the one thing that held it back is gone, and `without-fence`
shows that two pods writing at once would be noticed.

## Before a commit

Needs Go, helm and golangci-lint. The other targets are explained in the Makefile.

    make test
    make lint
    make chart    # when the chart changed

Comments say what the code cannot: why something is done, or what Contabo or
Kubernetes does that one would not guess. Words are plain and for someone who runs
servers, not for someone who knows this code. docs/what-was-tried.md says what was tried against
the real API; update that when it changes.

The subject of a commit is a plain imperative sentence without a prefix. The body says
why, what was seen, and what was tested with which result.
