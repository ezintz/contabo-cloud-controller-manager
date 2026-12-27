# Opening ports for Services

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

## Switching it on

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

## Removing it

Uninstalling the chart or setting `firewall.enabled: false` leaves the firewall, its rules and its servers as they
are, so **open ports stay open**. To remove everything:

1. Take the annotation off all Services and wait until the metric `contabo_ccm_firewall_openings{state="open"}` is 0.
2. Set `firewall.enabled: false`, or the controller would undo the next steps.
3. In Contabo's panel, check that every server is on another active firewall. **A server that is
   taken off its last one is open on every port.**
4. Take the servers off the controller's firewall, then delete it. Contabo refuses to delete one that still has
   servers.

## What is known about Contabo's firewall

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

## Limits

- All rules are written together. If Contabo refuses one of them, no new port opens for any Service until
  that Service is changed. The events of all asking Services then have Contabo's reason.
- The ports open on all configured servers, also on those where the Service has no pod.
- A new node needs an entry in `nodes`, and its server has to be on your own firewall first. A server that is taken out of
  `nodes` stays on the controller's firewall and is reported until a person takes it off.
- If somebody takes a server off your own firewall between the controller's reading and its assignment, a moment later, the server
  ends up on the controller's firewall alone. That is reported and not repaired.
