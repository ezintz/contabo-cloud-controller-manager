# Cloud controller manager for Contabo

A Kubernetes controller for clusters whose nodes are servers at
[Contabo](https://contabo.com). Its first and main job: when a node is lost, cut
the power of its server through Contabo's API and then tell Kubernetes that the
node is out of service, so that pods with volumes start on another node.

It can also [open ports in Contabo's firewall](#opening-ports-for-services) for Services that
ask for it. That part is separate, off by default, and has a login of its own.

> **An early release, tried on a real server once.** In a test at Contabo it cut the power of a server, and
> a program with a volume went on on another ([what was seen](#what-was-tried-on-a-real-server)). **A real hardware failure
> has not been tried, nor has the part for the firewall changed a real firewall.** Everything else was tested with a stand-in
> for Contabo, also in a local Kubernetes whose three nodes are containers
> ([what was tried](#what-was-tried-in-a-real-kubernetes)).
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

## What it does with a lost node

It switches a server off only if all of this holds:

1. The node has been silent (Ready is `Unknown`) for 10 minutes.
2. A pod on it that uses a volume claim cannot end, and a volume is still attached
   to the node. A node nobody waits for is left alone.
3. At least two other nodes, and more than half of all configured nodes, are Ready.
4. No other fence is open, nobody else has set the taint, and the last fence
   ended at least an hour ago.
5. The node is neither cordoned nor paused, and if it was while it was silent, that ended at
   least 5 minutes ago.
6. The node is in the configured list, and Contabo reports the configured address
   for the configured server id, with status `running` or `stopped`.
7. The controller itself does not run on that node.

Then, one step at a time:

1. It writes its intent into the Node's annotations. This succeeds only where a
   majority of the control plane agrees, so a controller that is cut off itself
   gets no further.
2. It stops the server, and again every minute while Contabo still says `running`.
3. It waits for two answers `stopped`, 15 seconds apart. An error, another
   status, another address or no answer never counts.
4. It sets the taint. Kubernetes moves the pods.
5. It removes the taint when somebody has started the server: the node has a new
   boot id, Contabo says `running`, and the node has been Ready for 2 minutes. If
   one of these is missing, the taint stays and a person is told.

Every step is recorded in annotations, so another copy of the controller can go on
where one stopped.

Before planned work on a node, cordon it, or pause it with the annotation
`contabo-ccm.ezintz.github.io/pause-until: "2026-12-31T18:00:00Z"`.

If the node is still silent when the cordon or pause ends, it gets **5 more minutes**
(`timing.resumeDelay`) before its server may be switched off, however long it was silent before: its server
may still be starting. If it is Ready again in that time, nothing happens. Every
further cordon or pause starts the 5 minutes anew. They hold back every stop: a fence that had not stopped the
server yet is dropped and begins anew afterwards, and a server that was stopped before and that Contabo reports as `running`
is not stopped again until they are over, because somebody may have started it. A
server that Contabo reports as `stopped` is off, so its node gets the taint without this wait.

**These 5 minutes can be lost.** Nothing on a node says when it was uncordoned, so only the memory of the copy that
leads has it. If another copy takes over in that time, or the leading one restarts, it does not know that there was a
cordon, and switches the server of a node that has been silent for 10 minutes off at once. The same goes for a pause whose annotation was removed;
one that ran out is still on the node and is known to every copy. A cordon that is set and
removed again within a moment can be missed altogether: the controller looks after every change, but at most once a second, not
while it waits for an answer from Contabo, and not while its connection to Kubernetes hangs. So uncordon a node
only once it is Ready, unless its server is meant to be switched off.

A cordon somebody forgot has the same effect: if the node then really fails, the
controller leaves it alone and its pods with volumes stay stuck. The example alert
`ContaboLostNodeCordoned` says so once the node has been silent for 20 minutes, the
usual delay of 10 and 10 more for work that takes longer than a restart. If the work is over or
the node really failed, uncordon it (`kubectl uncordon <node>`), and the controller
switches its server off if the node is still silent 5 minutes later. A cordoned node without such a stuck pod raises no alert, so
work on a drained node can take as long as it likes.

By default it is in a **dry run**: it reads the status of a lost node's server and
says what it would do, and switches nothing off and changes no node. It still
writes events and the lease that says which copy leads.

After five failed calls to Contabo in a row, the leading copy gives up: it ends,
Kubernetes restarts it, and it lets the other copy go first. While Contabo is down,
both therefore restart every few minutes.

## Opening ports for Services

A Service of the type LoadBalancer gets its ports opened in Contabo's firewall when it has this
annotation, and closed again when it is deleted or loses it:

    metadata:
      annotations:
        contabo-ccm.ezintz.github.io/open-firewall: "true"

Without the annotation nothing is opened, because clusters also have such Services for a
VPN only. What makes the Service answer on the nodes' public addresses is not part of this:
that is up to MetalLB, or whatever the cluster has.

**What is opened.** The ports in `spec.ports` with their protocol, TCP or UDP, on the servers of
all configured nodes. It is the Service's port, not its node port. Allowed senders are those
in `spec.loadBalancerSourceRanges`, or in Kubernetes' older annotation
`service.beta.kubernetes.io/load-balancer-source-ranges` when that field is empty. Without either,
everybody may send. The Service's `ipFamilies` decide about IPv4 and IPv6: each family it has
is opened to every address of that family, or to the listed ranges of that family. So a Service
with both families that lists only IPv4 ranges is not reachable over IPv6. A range that
cannot be read opens nothing.

**What may be opened** is only what `firewall.allow` in the configuration lists, which is empty by default.
Otherwise whoever may write a Service in any namespace could open the Kubernetes API
(6443) or that of Talos (50000) to the internet. A refused port gets an event on the Service
and a metric.

**The controller has a firewall of its own** at Contabo, which it creates when the first Service
asks. It knows it by its name together with a mark in its description that holds the cluster's
name. When only one of the two fits, or two firewalls fit, it changes nothing and reports
that. It changes no other firewall. Of those it only reads which servers are on them. Several firewalls on
one server add up, so your own firewall goes on as before.

**Your servers have to be on another firewall already.** A server on no firewall is open on
every port, and one that is put on its first firewall loses every port no rule accepts, the
Kubernetes API included. So the controller puts a server on its firewall only while Contabo shows it on another
active one with the rules in effect, which it reads right before. Otherwise it reports the server and leaves it alone.
It cannot take a server off a firewall or delete one: its client does not have these calls.

**Closing waits** for five minutes (`firewall.closeDelay`), so that a Service that is created again
is not interrupted. Opening does not wait. The wait is only remembered by the copy that leads. When
another one takes over it begins anew, so a port can stay open longer and never closes sooner.
Fewer allowed senders on the same Service wait in the same way. A port that is no longer in
`firewall.allow` closes at once when the new configuration is loaded.
**Emptying that list closes all these ports as soon as the program runs with it.**

**In doubt nothing changes.** If Kubernetes does not list the Services, or Contabo's answer is an error or
incomplete, all rules stay.

**Changes by others are undone** in the controller's own firewall: every five minutes
(`firewall.compareEvery`) and after every change of a Service it compares. A rule somebody adds there is
removed, at once if the port is not allowed and after the delay otherwise. If somebody switches the firewall off, it is
switched on again, but only while all its servers are on another one.

**It never holds up a fence.** It runs beside the part for lost nodes, with its own login, connections
and time limits, and does not end the process or give up leadership when it fails.

### Switching it on

1. Create a second API user at Contabo with a role for the firewalls: `READ` and `CREATE` on `/v1/firewalls`,
   `UPDATE` on `/v1/firewalls/:firewallId`, and `CREATE` on `/v1/firewalls/:firewallId/instances/:instanceId`.
   It needs no right on servers, and the login that stops servers needs none of these. This list was made from
   Contabo's description and not tried. Whoever steals this login may be able to change every firewall
   of the account.
2. Put its login into a Secret of its own, with the same four keys as the first one:

       kubectl -n kube-system create secret generic contabo-firewall-login \
         --from-file=client-id --from-file=client-secret \
         --from-file=api-user --from-file=api-password

3. Add to the values, and leave its dry run on:

       firewall:
         enabled: true
         credentialsSecret: contabo-firewall-login
         clusterName: production
         allow:
           - {protocol: tcp, ports: 443}

4. Annotate a Service and read its events (`kubectl describe service`). They say what would be opened. The log also
   names the servers that would be put on the firewall.
5. Set `firewall.dryRun: false`.

If the login is missing or refused, this part says so (event, log and metric) and does nothing, while lost nodes are dealt with
as before.

**A mistake in the `firewall` section** of the program's configuration, such as an unknown key or a time without a unit,
switches only this part off. Lost nodes are dealt with as configured, no port is opened or closed, and what is open
stays open. The log has an error that names the entry, the metric `contabo_ccm_firewall_config_error` is 1, and there is an example
alert for it. The chart refuses some of these mistakes already when it is installed.

### Removing it

Uninstalling the chart or setting `firewall.enabled: false` leaves the firewall, its rules and its servers as they
are, so **open ports stay open**. To remove everything:

1. Take the annotation off all Services and wait until the metric `contabo_ccm_firewall_openings{state="open"}` is 0.
2. Set `firewall.enabled: false`, or the controller would undo the next steps.
3. In Contabo's panel, check that every server is on another active firewall. **A server that is
   taken off its last one is open on every port.**
4. Take the servers off the controller's firewall, then delete it. Contabo refuses to delete one that still has
   servers.

### What is known about Contabo's firewall

Tried on a real account, by hand and not with this controller:

- A server can be on several firewalls, and their accept rules add up. On no firewall it is open on every port.
  On one, everything no rule accepts is dropped.
- Rules are for inbound traffic and accept only. Writing them replaces all rules of the firewall. Contabo's answer has one more at the end,
  which drops the rest and which nobody sent.
- After an assignment a server is `processing` and about 3 seconds later `ok`. A rule may take a few seconds more.
- Answers may list the same things in another order.
- A firewall can be deleted only when no server is on it.

This program's own code for listing the firewalls was tried on a real account as well, with every call that changes
something blocked. It read the existing firewall and the servers with their addresses and status correctly.
From that, its decision in a dry run was to create its own firewall and add the servers, and it refused port 6443.

**Not tried on the real API**: creating the firewall, writing rules, switching it on and assigning servers by this program; the role above; rules for IPv6 only; what Contabo does with
the rules of a firewall that is switched off and on; how many rules and senders it takes, apart from 15 entries of
ports per rule, which is from its description; how many calls it allows, and whether it counts them per API user
or for the whole account. This controller makes at most one call every
two seconds after a burst of 20, not counting logins and one repetition of a failed call.

### Limits

- All rules are written together. If Contabo refuses one of them, no new port opens for any Service until
  that Service is changed. The events of all asking Services then have Contabo's reason.
- The ports open on all configured servers, also on those where the Service has no pod.
- A new node needs an entry in `nodes`, and its server has to be on your own firewall first. A server that is taken out of
  `nodes` stays on the controller's firewall and is reported until a person takes it off.
- If somebody takes a server off your own firewall between the controller's reading and its assignment, a moment later, the server
  ends up on the controller's firewall alone. That is reported and not repaired.

## What was tried on a real server

Once, with version 0.1.0 and with the default times:

- The kubelet of a node was frozen. 10 minutes after Kubernetes missed the node, the controller cut the
  server's power through Contabo's API.
- It read `stopped` twice and set the taint about a minute later.
- A program with a volume on replicated storage wrote again on another node about a minute after the power was cut. No data was broken.
- After a person had started the server, the taint went away within minutes.

**Not tried**: a real hardware failure, and the part for the firewall changing a real firewall.

## What was tried in a real Kubernetes

`make e2e` starts Kubernetes 1.37 with three control plane nodes in local containers,
installs the image and the chart as they are, and loses nodes. A stand-in answers for
Contabo: a stop kills the node's container, and it says "stopped" only once the container is
gone. A StatefulSet and a Deployment write a numbered line to a volume every second.
It ran twice from beginning to end, 1 hour 40 minutes each, before the part for the firewall was written. In the table are the seconds
from the fault to the taint and to the first write of the StatefulSet's new pod, in the first and
the second run. In every fence no confirmed write was lost, and none was there twice.

| Case | Taint | First new write |
| --- | ---: | ---: |
| Power loss, and pods that leave a lost node after Kubernetes' usual five minutes | 395, 382 | 400, 391 |
| The node is cut off and its pods write on. They stopped before the taint | 133, 148 | 147, 151 |
| The leading copy ran on the lost node | 148, 139 | 167, 158 |
| Only the kubelet died, on the node of the leading copy | 270, 260 | 292, 289 |

All but the first use pods that leave after 30 seconds. Also tried:

- **Without the controller** (dry run) both pods were still stuck 17 minutes after a power loss.
  Kubernetes detached the Deployment's volume 361 seconds after its old pod had been
  deleted by force, in both runs.
- **No server was stopped and no taint set** while the node was cordoned, while two of three nodes
  were down or silent, and while Contabo was unreachable or answered nonsense, such as "stopped" for another
  address. A node that was still lost was fenced once the cordon was gone, a second node was Ready again
  or Contabo answered properly. In a later run of the cordoned case alone, the
  metric behind the alert for a cordoned node was 1 while the node was lost and gone after the fence.
  All of this was before a node got 5 more minutes after a cordon.
- **A lost node gets more time after its cordon.** The cordoned case ran again with that wait, set to one minute
  instead of five. Nothing was stopped in the 45 seconds after the cordon was gone; the stop came after
  66 seconds and the taint after 88. No confirmed write was lost, and none was there twice. The power
  loss and the lost leading copy ran once more with it as well, with the taint after 390 and 162 seconds.
- **Contabo accepts stops and the server runs on**: four stops, an alert, no taint.
- **The server is started again**: the taint stayed while the boot id was the old one and while
  Contabo said "stopped", and went away 15 seconds after both had changed.
- **A cross-check without the controller**: with the taint set by hand on a node that is cut off, the
  old pod wrote on for 15 to 20 seconds beside the new one. The test noticed that.

With the part for the firewall in the program, two cases ran once. The power loss went
as before (taint after 392 seconds, first new write after 403, none lost or there twice). In the case for the
firewall a Service got tcp 443 opened on all servers and tcp 6443, which was not allowed, refused; made again
within the delay it kept its port without a write to Contabo; deleted for good, its port closed after the 40
seconds set for the test. The firewall somebody else manages stayed as it was. The other nine cases did not
run again with this part.

In the second run one check failed: with two nodes lost, the test looked for the reason
in the events of the wrong one. The check was corrected. The program had done the right thing.

Kubernetes reports a node as lost after 43 to 54 seconds, or about 70 when its own controller
manager led on that node. From the intent to the taint it took 22 to 41 seconds, and from there
to the first new write 2 to 28. With the usual ten minutes of delay this adds up to about twelve
minutes.

Not shown by that. The [one test on a real server](#what-was-tried-on-a-real-server) showed some of it, once:

- everything about Contabo itself: how long a stop takes (there about a minute at most), whether "stopped" always means that the
  virtual machine has ended, what a server that hangs is reported as, and whether the small
  role described above is enough and is enforced.
- real storage. One kind worked there; no other was tried. The test's volumes are a directory all nodes share, with a small
  driver that attaches it to one node at a time. A real one takes its own time to
  attach, may refuse while it believes the lost node still uses the volume, and needs its own
  controller to be running on a node that is left.
- a real power cut. A killed container leaves the kernel and its cache behind, so what a database
  makes of a disk that lost its last writes is not tested.
- a new boot id. All containers share one kernel, so a node that is started again reports the
  old one, and the taint rightly stayed. The test then gives the node an id of its own at every start.
  The real server reported a new one, or its taint would have stayed.
- the usual ten minutes. The test uses the shortest delay the program takes, one minute; the real server was
  switched off after ten.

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

### Configuration

The chart writes this file from its values; the program reads it at the start
(`--cloud-config`). A misspelt key, a time without a unit, and a node, id or address
that is listed twice are refused, and the program does not start. A mistake in the `firewall` section only switches that part off,
unless the file is no longer valid YAML.

| Key | Default | Meaning |
| --- | --- | --- |
| `dryRun` | `true` | only `false` lets it act |
| `nodes[].name`, `.instanceId`, `.address` | | every node of the cluster, its Contabo server id and the public IPv4 or IPv6 address Contabo reports for it. With fewer than three it runs and never acts |
| `timing.delay` | `10m` | how long a node must be silent; at least `1m` |
| `timing.confirmGap` | `15s` | between the two readings of `stopped`; less than `5m` |
| `timing.repeatStop` | `1m` | until a server that still runs is stopped again |
| `timing.stopAlert` | `5m` | from the first stop until a person is told that it does not work |
| `timing.returnReady` | `2m` | how long a returned node must be Ready |
| `timing.taintAlert` | `1h` | how long the taint may stay before a person is told |
| `timing.cooldown` | `1h` | from the end of one fence to the next, on any node |
| `timing.resumeDelay` | `5m` | from the end of a cordon or pause until a node that is still silent may be switched off; above `1h` the program warns at the start, because no example alert covers this wait |
| `timing.giveUpLeadingAfter` | `5` | failed calls in a row until another copy is to lead |
| `contabo.apiURL`, `contabo.loginURL` | Contabo's | other addresses are for a stand-in |
| `contabo.checkEvery` | `1h` | between two readings of all servers that only show whether login, ids and addresses are right; at least `1m`. After no answer it is five minutes at most |
| `contabo.callTimeout` | `15s` | for one reading, stop or change of a firewall, with login and repeated tries. Must be shorter than what the lease leaves (20 seconds), or two copies could act at once; the program checks this |
| `firewall.enabled` | `false` | whether ports are opened for Services |
| `firewall.dryRun` | `true` | only `false`, not `no` or `off`, lets this part act; the `dryRun` above is for lost nodes only |
| `firewall.clusterName` | | tells the cluster's firewall apart from others in the account; needed when enabled. After a change the controller no longer knows its firewall |
| `firewall.name` | `contabo-ccm-<clusterName>` | the name of the controller's own firewall, which must not exist yet |
| `firewall.allow[].protocol`, `.ports` | none | what may be opened at all: `tcp` or `udp`, and a port or a range such as `30000-30100`. Emptying the list closes the open ports as soon as the program runs with it |
| `firewall.closeDelay` | `5m` | from the last Service that asked until a port closes |
| `firewall.compareEvery` | `5m` | how often the firewall is compared when no Service changes; at least `1m` |

The login is read from the files `client-id`, `client-secret`, `api-user` and
`api-password` in `--contabo-credentials-dir` before every call, so a changed Secret
needs no restart. The one for the firewall is read in the same way from
`--contabo-firewall-credentials-dir`. `--node-name`, or the variable `NODE_NAME`, says which node a copy
runs on. The remaining flags are those of every cloud controller manager. Its usual
controllers (`cloud-node-controller`, `cloud-node-lifecycle-controller`,
`service-lb-controller`, `node-route-controller`) are off, and refuse to work when
switched on, because nothing is behind them yet.

### Rights in the cluster

| Right | Why |
| --- | --- |
| list, watch `nodes` | which nodes are silent and how many are Ready |
| patch `nodes`, only the configured ones and not in a dry run | the record of a fence and the taint |
| list, watch `pods` in all namespaces | whether a pod is stuck on a lost node |
| list, watch `volumeattachments` | whether a volume is still attached there |
| get, update one `lease`, create `leases`, in its own namespace | which copy leads |
| create, patch `events` in `default` and its own namespace | telling what happens; events about nodes are kept in `default` |
| list, watch `services` in all namespaces, only with `firewall.enabled` | which Services ask for ports |
| create, patch `events` in all namespaces, only with `firewall.enabled` | events about a Service are kept in its namespace |

It has no right to read Secrets: the kubelet mounts the login into the pod. Reading
pods does show their environment, though not the Secrets behind it.

Patching a node is a strong right: whoever takes over the controller can taint any
configured node and have its pods removed by force.

### When its own node is lost

The two copies run on different nodes. If the leader's node is lost, the other copy
takes over within about a minute, long before the ten minutes are up. After 30
seconds Kubernetes also starts a new second copy on a third node, if there is one.
The old pod stays "Terminating" until the lost node gets the taint; then Kubernetes
removes it by force. That is harmless: its server is off, and it keeps nothing on
disk. The chart does not tolerate the taint, so no copy starts on that node before
it is back in service.

When only the kubelet died, the leading copy on that node goes on, and it never switches
off its own node. It loses its leadership all the same: about two minutes after its pod was told to
end, Kubernetes refuses the pod's login. In the test another copy led about four minutes
after the fault.

### Metrics

On port 10258 at `/metrics`, over HTTPS with a certificate made at the start. They
can be read without a login from inside the cluster. The chart can make a
ServiceMonitor and [example alerts](charts/contabo-cloud-controller-manager/alerts.yaml).

| Metric | Meaning |
| --- | --- |
| `contabo_ccm_build_info{version,commit,go_version}` | always 1; which version of this program runs. From both copies. Up to 0.1.2 it was exported as `kubernetes_build_info`, which the usual Prometheus alert `KubeVersionMismatch` took for a version of Kubernetes |
| `contabo_ccm_leading` | 1 on the copy that leads |
| `contabo_ccm_dry_run` | 1 in a dry run |
| `contabo_ccm_fence_state{node,state}` | 1 for the state the node's fence is in: `none`, `opened`, `stopping`, `stopped-seen`, `out-of-service` or `damaged` |
| `contabo_ccm_alert{reason,node}` | 1 while a person is needed, and for two minutes after: `config`, `record`, `power-backend`, `power-status`, `not-stopping`, `held`, `cooldown`, `return`, `taint-stays` |
| `contabo_ccm_not_fenced{node,reason}` | 1 while a node has been silent for `timing.delay`, a pod with a volume is stuck on it, and its fence does not begin: `cordoned`, `paused`, `too-few-ready`, `not-configured`, `own-node` (the leading copy runs on it), `foreign-taint` (somebody else has taken a node out of service), `other-fence` (another node's comes first), `resume-delay` (its cordon or pause ended less than `timing.resumeDelay` ago), `dry-run`, or a reason of `contabo_ccm_alert`. The series is absent otherwise |
| `contabo_ccm_server_check{node,result}` | 1 for what the last regular reading of the node's server showed: `ok`, `refused` (the login or its rights), `not-found` (the id), `wrong-server` (the address), `unclear` (a status in which it would not be touched) or `no-answer`. From both copies |
| `contabo_ccm_actions_total{action,result}` | steps of a fence; result `done`, `failed`, `conflict` or `write-failed` |
| `contabo_ccm_contabo_calls_total{call,result}` | readings (`status`) by answer, and stops by `accepted` or `failed` |
| `contabo_ccm_contabo_call_duration_seconds{call}` | how long these took |
| `contabo_ccm_last_step_timestamp_seconds` | when the leader last looked at the cluster |

The part for the firewall has its own. All but the first exist only while it is on:

| Metric | Meaning |
| --- | --- |
| `contabo_ccm_firewall_config_error` | 1 while the `firewall` section has a mistake, which switches this part off. From both copies |
| `contabo_ccm_firewall_dry_run` | 1 in its dry run. From both copies |
| `contabo_ccm_firewall_refused{namespace,service,protocol,port,reason}` | 1 for a port that is asked for and not opened: `not-allowed`, `protocol`, or, with port 0 for the whole Service, `annotation`, `no-load-balancer`, `sender` or `no-address-family` |
| `contabo_ccm_firewall_problem{reason}` | 1 while something is in the way: `login`, `contabo` (no usable answer), `services` (Kubernetes does not list them), `ambiguous` (not certain which firewall is its own), `inactive` (switched off, and unsafe to switch on), `rules-differ` (Contabo took the rules and shows others) or `unknown-server` (on the firewall and not in `nodes`) |
| `contabo_ccm_firewall_server{node,state}` | 1 for how the node's server stands to the controller's firewall: `in-effect`, `pending`, `failed`, `not-on-it`, `no-other-firewall` (left alone), `only-firewall` (your own firewall is missing) or `wrong-server` (the address) |
| `contabo_ccm_firewall_openings{state}` | openings, each one port or range for one range of senders: `asked`, `open`, and `closing` for those that wait to be closed |
| `contabo_ccm_firewall_steps_left` | changes at Contabo that are still to be made; in a dry run they never are |
| `contabo_ccm_firewall_actions_total{action,result}` | `create`, `write-rules`, `activate` and `assign`, `done` or `failed`; `step` with `panic` is a mistake in the program |
| `contabo_ccm_firewall_last_comparison_timestamp_seconds` | when Contabo's firewalls were last read and compared |

Only the leader reports states, alerts, nodes that are not fenced and the last step. The regular readings are not in
`contabo_ccm_contabo_calls_total`, and when they fail, no copy gives up leading. The usual metrics of a Go
program and of the Kubernetes client are there too.

## Develop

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

### Release

Pushing a tag such as `v0.1.0` starts `.github/workflows/release.yml`. Each step waits for the one before:

1. Everything CI checks: tests, lint, the generated client, the chart, and that the image builds and starts.
2. The image goes into `ghcr.io/ezintz/contabo-cloud-controller-manager` and
   `docker.io/ezintz/contabo-cloud-controller-manager`, signed with cosign under the identity of the workflow.
3. The image on ghcr.io gets its SLSA provenance.
4. The chart goes into `ghcr.io/ezintz/charts`, signed in the same way, and the GitHub release is published.
5. The description on Docker Hub is set.

A tag that already has a GitHub release is refused at step 2, so that "Re-run all jobs" cannot replace what was released.

So a version with a chart and a GitHub release is complete. If step 3 fails, the image is in the registries without either.
For Docker Hub it needs the repository variable `DOCKERHUB_USERNAME` and the secret `DOCKERHUB_ACCESS_TOKEN`.

**When the provenance fails**, only the job `provenance / final` is red. The one that does the work,
`provenance / generator`, reports success even when its steps failed, so `gh run rerun --failed` does not repeat it
and fails again. Rerun it by its own id; the later steps follow by themselves:

    gh run view <run> --json jobs --jq '.jobs[] | select(.name == "provenance / generator") | .databaseId'
    gh run rerun --job <id>

To check that what you downloaded was built by that workflow, from the tag you
expect, with [cosign](https://github.com/sigstore/cosign) (releases after 0.1.0;
for the chart, put `ghcr.io/ezintz/charts/contabo-cloud-controller-manager` in
place of the image):

    VERSION=0.2.0
    cosign verify \
      --certificate-identity "https://github.com/ezintz/contabo-cloud-controller-manager/.github/workflows/release.yml@refs/tags/v$VERSION" \
      --certificate-oidc-issuer https://token.actions.githubusercontent.com \
      "ghcr.io/ezintz/contabo-cloud-controller-manager:$VERSION"

From 0.1.2 on, the image on ghcr.io also has SLSA level 3 provenance, which
[slsa-verifier](https://github.com/slsa-framework/slsa-verifier) checks by digest:

    VERSION=0.2.0
    IMAGE=ghcr.io/ezintz/contabo-cloud-controller-manager
    DIGEST=$(docker buildx imagetools inspect "$IMAGE:$VERSION" --format '{{.Manifest.Digest}}')
    slsa-verifier verify-image "$IMAGE@$DIGEST" \
      --source-uri github.com/ezintz/contabo-cloud-controller-manager --source-tag "v$VERSION"

## Licence

[MPL-2.0](LICENSE)
