# Opening ports for Services

A Service of the type LoadBalancer gets its ports opened in Contabo's firewall while it has this annotation:

    metadata:
      annotations:
        contabo-ccm.ezintz.github.io/open-firewall: "true"

This only opens the firewall. MetalLB, or whatever the cluster has, still has to make the Service answer on the nodes'
public addresses.

- **Ports**: those in `spec.ports`, not the node ports, on the servers of **all** configured nodes, also those without
  a pod of the Service. Only what `firewall.allow` lists is opened. It is empty by default, because otherwise whoever
  may write a Service could open the Kubernetes API to the internet.
- **Senders**: those in `spec.loadBalancerSourceRanges`, or in Kubernetes' older annotation
  `service.beta.kubernetes.io/load-balancer-source-ranges` when that is empty. Without either, everybody. Only the address families in the
  Service's `ipFamilies` are opened, so a Service with both families that lists only IPv4 ranges is not reachable
  over IPv6.
- **Closing** waits for five minutes (`firewall.closeDelay`), or longer when another copy takes over meanwhile. A port
  that is no longer in `firewall.allow` closes at once. **Emptying that list closes all these ports.**

## Your servers have to be on another firewall already

At Contabo, a server on no firewall is open on every port. On its first one it loses every port no rule accepts, the
Kubernetes API included. The rules of several firewalls add up.

So the controller has a firewall of its own and puts a server on it only while another active firewall holds that
server with its rules in effect. Otherwise it reports the server and leaves it alone. It never changes your
firewalls, takes a server off one or deletes one.

It knows its own firewall by the name together with a mark in the description. When only one of the two fits, or two
firewalls fit, it changes nothing. In its own firewall it undoes what others change, every five minutes
(`firewall.compareEvery`) and whenever a Service that asks changes.

When Kubernetes or Contabo gives no complete answer, all rules stay. Nothing in this part holds up a fence.

## Switching it on

1. Create a second API user at Contabo with `READ` and `CREATE` on `/v1/firewalls`, `UPDATE` on
   `/v1/firewalls/:firewallId`, and `CREATE` on `/v1/firewalls/:firewallId/instances/:instanceId`. This list comes from
   Contabo's description and was not tried. Whoever steals this login may be able to change every firewall of the
   account.
2. Put its login into a Secret, with the same four keys as the first one:

       kubectl -n kube-system create secret generic contabo-firewall-login \
         --from-file=client-id --from-file=client-secret \
         --from-file=api-user --from-file=api-password

3. Add to the values:

       firewall:
         enabled: true
         credentialsSecret: contabo-firewall-login
         clusterName: production
         allow:
           - {protocol: tcp, ports: 443}

4. Annotate a Service and read its events (`kubectl describe service`). They say what would be opened. The log also
   names the servers that would be put on the firewall.
5. Set `firewall.dryRun: false`.

A mistake in the `firewall` section switches only this part off. What is open stays open, the log names the entry and
the metric `contabo_ccm_firewall_config_error` is 1.

## Removing it

Uninstalling the chart or setting `firewall.enabled: false` **leaves the ports open**. To remove everything:

1. Take the annotation off all Services and wait until the metric `contabo_ccm_firewall_openings{state="open"}` is 0.
2. Set `firewall.enabled: false`, or the controller undoes the next steps.
3. In Contabo's panel, check that every server is on another active firewall. **A server that is taken off its last
   one is open on every port.**
4. Take the servers off the controller's firewall, then delete it.

## Limits

- All rules are written together. If Contabo refuses one, no new port opens for any Service until that Service is
  changed. The events of all asking Services have Contabo's reason.
- A server that is taken out of `nodes` stays on the controller's firewall and is reported until a person takes it off.
- If somebody takes a server off your own firewall in the moment between the controller's reading and its assignment, the
  server ends up on the controller's firewall alone. That is reported and not repaired.
- It makes at most one call every two seconds after a burst of 20, not counting logins and one repetition of a failed
  call. How many calls Contabo allows is not known.
