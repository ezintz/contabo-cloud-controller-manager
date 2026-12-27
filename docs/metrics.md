# Metrics

On port 10258 at `/metrics`, over HTTPS with a certificate made at the start. They
can be read without a login from inside the cluster. The chart can make a
ServiceMonitor and [example alerts](../charts/contabo-cloud-controller-manager/alerts.yaml).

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
