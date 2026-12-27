# What it does with a lost node

It switches a server off only if all of this holds:

1. The node has been silent (Ready is `Unknown`) for 10 minutes.
2. A pod on it that uses a volume claim cannot end, and a volume is still attached to the node.
3. At least two other nodes, and more than half of all configured nodes, are Ready.
4. No other fence is open, nobody else has set the taint, and the last fence that stopped a server ended at
   least an hour ago.
5. The node is neither cordoned nor paused, and if it was while it was silent, that ended at least 5 minutes ago.
6. Contabo reports the configured address for the configured server id, with the status `running` or `stopped`.
7. The leading copy of the controller does not run on that node.

Then, one step at a time:

1. It writes its intent into the Node's annotations. This succeeds only where a majority of the control plane
   agrees, so a controller that is cut off itself gets no further.
2. It stops the server, and again every minute while Contabo still says `running`.
3. It waits for two answers `stopped`, 15 seconds apart. Nothing else counts as off.
4. It sets the taint.
5. It removes the taint once the node has a new boot id and has been Ready for 2 minutes, and Contabo says
   `running`. If the node is Ready and one of the others is missing, the taint stays and a person is told.

Another copy can go on from the annotations at any step.

The [times](configuration.md) can be changed. In a dry run it only reads the server's status and says what it
would do.

## Planned work

Cordon the node, or pause it with the annotation
`contabo-ccm.ezintz.github.io/pause-until: "2026-12-31T18:00:00Z"`. This holds back every stop, and also the taint
for a server that was already stopped.

**Uncordon a node only once it is Ready**, unless its server is meant to be switched off. A node that is still
silent gets 5 more minutes (`timing.resumeDelay`), because its server may still be starting. That wait can be lost:
Kubernetes does not record when a node was uncordoned, so only the leading copy knows it. If another copy takes over
or the leading one restarts, the server can be switched off at once. The same goes for a pause whose annotation was
removed, but not for one that ran out.

A server the controller had stopped before the cordon or pause gets its taint without this wait if Contabo reports it
as `stopped`. If Contabo reports it as `running`, somebody may have started it, so it is not stopped again before the
wait is over.

**A forgotten cordon** leaves the pods of a node that really failed stuck. The example alert `ContaboLostNodeCordoned`
fires once such a node has been silent for 20 minutes.

## When Contabo does not answer

After five failed calls in a row, the leading copy ends itself so that the other one can try, unless it is in a dry
run. While Contabo is down, both restart every few minutes.

## When its own node is lost

The other copy takes over within about a minute. The old pod stays "Terminating" until the lost node gets the taint.

When only the kubelet died, the leading copy on that node goes on, but never switches off its own node. About two
minutes after its pod was told to end, Kubernetes refuses the pod's login and it loses its leadership. In the test
another copy led about four minutes after the fault.
