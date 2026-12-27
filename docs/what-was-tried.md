# What was tried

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
  role [described above](../README.md#read-this-before-you-think-of-using-it) is enough and is enforced.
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
