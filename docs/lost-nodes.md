# What it does with a lost node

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

## When its own node is lost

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
