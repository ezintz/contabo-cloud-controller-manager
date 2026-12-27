# Configuration

The chart writes this file from its [values](../charts/contabo-cloud-controller-manager/values.yaml). A misspelt key, a time without a unit, or a node, id or address that is
listed twice keeps the program from starting. A mistake in the `firewall` section only switches that part off, unless
the file is no longer valid YAML.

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

A changed login needs no restart: the files `client-id`, `client-secret`, `api-user` and `api-password` are read before
every call.

## Rights in the cluster

The controller cannot read Secrets. Its strongest right is to patch the configured nodes, which a dry run does not have:
whoever takes over the controller can taint any of them and have its pods removed by force. The others are explained in
the chart's [rbac.yaml](../charts/contabo-cloud-controller-manager/templates/rbac.yaml).
