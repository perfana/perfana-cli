# Command Reference

## Global flags

| Flag | Default | Description |
|------|---------|-------------|
| `--config` | `~/.perfana-cli/perfana.yaml` | Path to config file |

## `perfana-cli init`

Initialize configuration for Perfana. Creates `~/.perfana-cli/perfana.yaml` with connection settings.

```bash
perfana-cli init [flags]
```

### Flags

| Flag | Default | Description |
|------|---------|-------------|
| `--apiUrl` | | Perfana API base URL (e.g. `http://localhost:3001`) |
| `--apiKey` | | Perfana API key |
| `--clientIdentifier` | | Client identifier (for Perfana Cloud) |
| `--systemUnderTest` | | System under test name |
| `--environment` | | Test environment name |
| `--workload` | | Workload name |
| `--clientCertPath` | | Path to PEM client certificate (mTLS) |
| `--clientKeyPath` | | Path to PEM private key (mTLS) |

### Example

```bash
perfana-cli init \
  --apiUrl https://acme.perfana.cloud \
  --apiKey "$PERFANA_API_KEY" \
  --systemUnderTest "WebShop" \
  --environment "acceptance" \
  --workload "peak-load"
```

## `perfana-cli run start`

Start a Perfana test session with full event lifecycle orchestration. Runs until the duration elapses, or until all keep-alive participants finish if any are configured, or until the process is killed.

```bash
perfana-cli run start [flags]
```

### Flags

| Flag | Default | Description |
|------|---------|-------------|
| `--overlay` | | Config file applied on top of `--config`; its values win, and `events` and `test.tags` are combined with its events running last |
| `--analysisStartOffset` | `PT5M` | Offset before analysis starts (typically the ramp-up window), ISO 8601 format |
| `--analysisEndOffset` | | Offset before analysis ends (trims the cool-down tail), ISO 8601 format |
| `--duration` | `PT20M` | Total test duration in ISO 8601 format. Analysis offsets select the time range to analyse within it |
| `--version` | `1.0.0` | Version of the system under test |
| `--tags` | `k6,jfr` | Comma-separated tags for the test session |
| `--annotation` | | Annotation message for the test session |
| `--buildResultsUrl` | | URL to CI build results |
| `--variable` | | Variables as `key=value` (repeatable) |
| `--deeplink` | | Deep links as `title\|url` (repeatable) |

### Duration format

Durations use ISO 8601 format:
- `PT30S` - 30 seconds
- `PT5M` - 5 minutes
- `PT1H` - 1 hour
- `PT1H30M` - 1 hour 30 minutes

### Lifecycle

1. **Init** - registers the test session with Perfana
2. **BeforeTest** - runs pre-test events synchronously (e.g. deploy infrastructure, wait for readiness)
3. **StartTest** - begins the test. Events with `continueOnKeepAliveParticipant: true` run asynchronously; others run sequentially
4. **KeepAlive** - heartbeats every 30 seconds. When all keep-alive participants signal done, the test stops early
5. **CheckResults** - queries Perfana for analysis results
6. **AfterTest** - runs post-test cleanup events

### Exit code

`run start` follows the overall result Perfana gives the test run. It waits up to 1 minute for Perfana to complete the run and up to 30 minutes in total for the analysis.

| Outcome | Exit code |
|---------|-----------|
| Overall result is a pass | 0 |
| No verdict: no SLOs and nothing to compare with, or a Baseline-mode run without SLOs | 0, with a warning |
| Overall result is a fail | 1 |
| Run marked invalid | 1 |
| SLO checks or anomaly detection could not be completed | 1 |
| No result in time, or Perfana unreachable for about 5 minutes | 1 |

A regression that does not fail the run (accepted, Baseline mode, or a workload set not to fail on regressions) is still printed. SLOs that Perfana could not judge are shown as `NOT JUDGED`.

The exit code is also 1 on configuration errors, when the run is aborted by a signal, and when an event fails while `scheduler.failOnError` is `true`.

### Example

```bash
perfana-cli run start \
  --analysisStartOffset=PT2M \
  --duration=PT22M \
  --version="2.1.0" \
  --tags="gatling,sprint-42" \
  --annotation="Sprint 42 regression test" \
  --deeplink "Dashboard|https://grafana.example.com/d/abc" \
  --variable "region=eu-west-1"
```

## `perfana-cli run stop`

Stop a currently running Perfana test session.

```bash
perfana-cli run stop
```

## `perfana-cli version`

Print version, commit hash, and build date.

```bash
perfana-cli version
```

Output:
```
perfana-cli 1.0.0 (commit: a1b2c3d, built: 2026-04-13T10:00:00Z)
```

## Environment variables

| Variable | Description |
|----------|-------------|
| `PERFANA_API_KEY` | API key (can be used in `perfana.yaml` as `${PERFANA_API_KEY}`) |
