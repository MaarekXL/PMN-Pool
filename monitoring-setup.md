# PMN Pool monitoring

Use Docker Compose to run Prometheus and Grafana alongside a configured PMN bridge. Start the bridge and verify its local metrics endpoint before starting the monitoring services.

```sh
docker compose -f docker-compose-monitoring.yml up -d
```

Open Grafana at http://127.0.0.1:3000 and set a unique administrator password on first login. The Compose file uses a fresh named volume for Grafana state.

1. Add a Prometheus data source with the URL `http://prometheus:9090`.
2. Import [the mining dashboard](misc/grafana-templates/kas_dashboard.json) and select the Prometheus data source. The [wallet dashboard](misc/grafana-templates/kas_w_price_dashboard.json) is also available.
3. Check Prometheus targets on http://127.0.0.1:9090 if the panels show no data. Configure `docker/prometheus.yml` so the target can reach your bridge. On Linux, a Docker container cannot reach a host service bound exclusively to host loopback.

Use the [single-server deployment guide](docs/single-server.md) for private metrics endpoints and the hardened service profile.
