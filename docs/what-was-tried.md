# What was tried

## On a real server

Once, with version 0.1.0 and the default times. The kubelet of a node was frozen. 10 minutes after Kubernetes missed
the node, the controller cut the server's power. About a minute later it had read `stopped` twice and set the taint, and
a program with a volume on replicated storage wrote again on another node. No data was broken. After a person had started the server, the taint went away within minutes.

## In a local Kubernetes

`make e2e` runs Kubernetes 1.37 with three control plane nodes in containers and a stand-in for Contabo that kills a
node's container. A StatefulSet and a Deployment write to volumes every second. It ran twice from beginning to end,
before the firewall part was written. No confirmed write was lost in any fence, and none was there twice.

Seconds from the fault, in the first and the second run, with a delay of one minute instead of ten:

| Case | Taint | First new write |
| --- | ---: | ---: |
| Power loss, and pods that leave a lost node after Kubernetes' usual five minutes | 395, 382 | 400, 391 |
| The node is cut off and its pods write on. They stopped before the taint | 133, 148 | 147, 151 |
| The leading copy ran on the lost node | 148, 139 | 167, 158 |
| Only the kubelet died, on the node of the leading copy | 270, 260 | 292, 289 |

All but the first use pods that leave after 30 seconds. With the usual delay a fence takes about twelve minutes.

- **Without the controller** both pods were still stuck 17 minutes after a power loss.
- **Nothing was stopped or tainted** while the node was cordoned, while two of three nodes were down or silent, and
  while Contabo was unreachable or answered nonsense.
- **After a cordon**, with the wait set to one minute, the stop came after 66 seconds. This ran once, later.
- **When Contabo accepted stops and the server ran on**, there were four stops, an alert and no taint.
- **The taint stayed** while the boot id was the old one or Contabo said `stopped`.
- **With the taint set by hand** on a node that was only cut off, the old pod wrote on for 15 to 20 seconds beside the
  new one. The test noticed that.
- **The firewall part**: a Service got an allowed port opened and another one refused, kept its port when it was made
  again within the delay, and lost it when it was deleted for good. With this part in the program, only this case and the
  power loss ran.

## Contabo's firewall

By hand on a real account: the rules of several firewalls add up, a server on none is open on every port, and new rules
are in effect after a few seconds. The program's own code only listed the real firewalls.

## Not tried

- A real hardware failure, and what Contabo reports for a server that hangs or is cut off.
- Whether `stopped` always means that the virtual machine has ended.
- Whether the small roles for the API users are enough and are enforced.
- Other storage than the one kind on the real server. A driver may take its own time to attach a volume, or refuse while
  it believes that the lost node still uses it.
- Creating a real firewall, writing its rules and assigning servers by this program.
