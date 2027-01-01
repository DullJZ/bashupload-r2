# BashUpload Go → Grafana Alloy

1. Create the `bashupload` namespace first and deploy both Web and cleanup using [the opt-in metrics settings](../../charts/bashupload/README.md). Check that your CNI enforces ingress policy before enabling the unauthenticated listener. Do not publish 9090 through a public Service, Nginx or hostPort.
2. Use one central Alloy instance in `monitoring`, running as ServiceAccount `metrics-alloy` with Pod label `app.kubernetes.io/name=metrics-alloy`. Apply `kubectl apply -f docs/metrics/rbac.yaml` after both namespaces exist. The Role grants Pod list/watch only in `bashupload`. Adapt the namespaces, binding, policy selectors and discovery filters together for other installations.
3. Append [bashupload.alloy](bashupload.alloy) to the central configuration, using your existing `prometheus.remote_write.cloud.receiver`. Keep credentials in the collector's Secret. Do not also scrape from each log collector. Validate the combined configuration with `alloy validate` and reload Alloy.
4. Check `up{job="bashupload"}` for each Web node and the cleanup process. No series means discovery, permissions or delivery may be missing; `0` indicates a failed scrape. The stable `instance` assumes one process per node and role. Check the [metric definitions and PromQL examples](../../docker/go/README.md#监控与日志).

Before removing a policy, disable the listener and wait for old Pods to exit or ensure an equivalent policy remains active. Removing only the collector does not disable the endpoint.
