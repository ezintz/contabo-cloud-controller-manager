# Configuration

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

## Rights in the cluster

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
