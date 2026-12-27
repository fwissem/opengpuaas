# Example Grafana dashboard

`opengpuaas-dashboard.json` is an example. It is built only on the metrics of OpenGPUaaS (`opengpuaas_*` from the controller, `portal_*` from the portal) and on `up` of the project's two scrape jobs. It is not installed with the application, and nothing in the project depends on it. Copy it and change it to suit your site. The metrics are described in the admin guide, "Metrics".

OpenShift's own console has no Grafana. Its Observe pages query the same data, so the dashboard is for a Grafana you run yourself, for example from the community Grafana Operator.

## Data source

The metrics are scraped by the platform Prometheus. Read them through the Thanos querier of `openshift-monitoring`, with a token of a ServiceAccount bound to the ClusterRole `cluster-monitoring-view`:

```sh
oc create namespace my-grafana
oc -n my-grafana create serviceaccount grafana-reader
oc adm policy add-cluster-role-to-user cluster-monitoring-view -z grafana-reader -n my-grafana
oc -n my-grafana create token grafana-reader --duration=24h   # or a long-lived token Secret
```

In Grafana, add a Prometheus data source:

- URL: `https://thanos-querier.openshift-monitoring.svc:9091` from inside the cluster, or the `thanos-querier` Route of `openshift-monitoring` from outside.
- HTTP header `Authorization` with the value `Bearer <token>`.
- TLS: trust the service CA (inside the cluster) or the router's CA (outside). Do not turn off certificate checks.

`cluster-monitoring-view` reads every metric of the cluster. Keep the token in Grafana's secure fields and nowhere else.

## Import

In Grafana, Dashboards, New, Import, upload the JSON file and pick the data source. The dashboard selects its data source with the `datasource` variable, so the same file works with any Prometheus data source.

Variables:

- `pool`: the pools, from the `pool` label of `opengpuaas_pool_devices`.
- `namespace`: the namespaces with reservations, from `opengpuaas_assignments`. The platform Prometheus keeps the target's own `namespace` label (the application's namespace) and stores the metric's `namespace` label as `exported_namespace`, so the dashboard filters on `exported_namespace`. With a scraper that honours the metric's labels, replace `exported_namespace` with `namespace`.

## Panels

- Health: `up` of the jobs `opengpuaas-controller-metrics` and `opengpuaas-portal-metrics` (the names of the metrics Services). Rename them if your overlay renames the Services.
- Assignments: by phase, by pool and phase, per namespace; expiring within 3 days and expired, per namespace. These series exist only while assignments exist.
- Quotas: each team's used memory and limit per pool, and used over limit (above 1: over quota).
- Pools and placement: devices per pool, size and state; what remains of each card; placements and rejections per second; the queue length; time to reserved (p50, p90 and p99 over one hour); expiry actions per hour; cards reserved for whole-card use.
- Expiry: pods stopped and assignments deleted at the deletion date.
- Portal: requests by status code, write requests by route and code, SubjectAccessReviews by result.

## Billing dashboard

`opengpuaas-billing-dashboard.json`, "Consumption and cost per team", shows the billing metrics (decision 16) with the variables `month` (the current or the previous month, UTC), `team` and `pool`: cost units, reserved GB-hours and card-hours and used GPU-hours (best effort) per team, the GB-hours over the month, the top 20 namespaces by cost units, the unpriced GB-hours (should be 0), the open intervals per pool, the ledger's readiness and the record's write errors, and a collapsed row per organisation (empty while the organisation key is off). The figures are month-to-date gauges: it reads them by value (`last_over_time` over the time range, `max without (instance, pod)` across the controller's replicas), never with `rate()` or `increase()`; only the event counters (`_total`) are read with `increase()`. Cost units are not money; the portal's billing report and its exports remain the reference.

It shows every team's and organisation's figures, which the portal shows only to administrators: import it into a Grafana folder that only administrators can view.

A test (`internal/portal/dashboard_test.go`) checks that every query of both files uses only metric names the code registers, or `up` of the two jobs, and that no query takes the rate of a billing figure.
