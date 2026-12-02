# Build startup latency and builder setup

`docker buildx build` emits one `buildx.build.startup` span per invocation that
enters the build handler. It starts at handler entry, before builder lookup, and
ends when the client first receives a solver vertex with a `Started` timestamp.
It uses the command's existing tracer provider and export configuration. No new
metric instrument or exporter is installed.

Multiple platforms share one observation. Cached vertices count as progress;
client-generated bootstrap/policy messages do not. Existing build spans retain
their command parent rather than becoming children of the short-lived span.

`buildx.startup.outcome` distinguishes:

- `first_progress`: the client received a started solver vertex.
- `error`, `canceled`, `deadline_exceeded`: termination before first progress.
- `completed_without_progress`: successful return without a started vertex.

Cancellation and deadline classification recognizes wrapped context errors and
gRPC status codes, including the remote driver's transport errors.

`driver` is added once builder loading succeeds; early failures can lack it.
`buildx.version` identifies the client. CI/job/repository resource attributes
come from the existing CI OTel configuration in the delivery patch stack.
A later build failure does not change an already recorded startup outcome.

This measures client preparation and time to first solver progress, including
Dockerfile/context loading. It is not worker queue time, time to the first RUN,
or total build duration. It covers `build`, including frontend calls made with
`--call`; it does not cover `bake`, library callers, argument/plugin failures
before the handler, or the preceding runner `buildx create` commands. Runner
retries/backoff and builder setup need a separate measurement, not a duration
added to every build that reuses the builder.

## Builder setup duration

`buildx.builder.create` spans cover each `buildx create` invocation, including
store access, builder initialization and optional `--bootstrap`. Attributes are
`driver`, `buildx.version`, `buildx.create.append`, `buildx.create.bootstrap`,
`buildx.create.leave` and `buildx.create.outcome` (success/error/canceled/deadline_exceeded).
Some existing initialization errors stringify the underlying cause; those retain
the generic `error` outcome. Error details remain on the trace.

The runner template creates an amd64 node and appends arm64 without `--bootstrap`,
and may retry each command. That is two or more create spans per CI job, not one
create per image build. External retry sleeps and cleanup between attempts are
outside the spans. Do not sum create duration into every subsequent build.
Exclude `@buildx.create.leave:true` when measuring creation. Graph create duration
and outcomes separately from build startup, optionally splitting append/bootstrap.

The existing CI OTel configuration now runs inside `TraceCurrentCommand`, before
resource/exporter creation. Build, Bake and Create therefore share endpoint
discovery and CI/job/repository attributes; explicit OTel settings are preserved.

## Datadog notebook and SLO configuration

After porting and releasing this patch through Compute delivery, first verify spans
from real CI jobs using:

```text
env:prod service:buildx resource_name:buildx.build.startup @ci.job.id:*
```

Do not require `driver:kubernetes` when counting initialization failures: the
driver may not yet be known. Scope all queries to the same supported CI population.

Generate the following span-based metrics (proposed names):

| Metric | Aggregation | Additional filter |
| --- | --- | --- |
| `ci.buildx.startup.attempts` | Count `*` | none |
| `ci.buildx.startup.duration` | Distribution `@duration` | `@buildx.startup.outcome:first_progress` |

Group attempts by `buildx.startup.outcome` (metric tag `outcome`); optionally group
both by repository and client version. Do not group by job ID, trace ID or pod.
Check the distribution's units: APM duration is in nanoseconds. Plot successful
startup p50/p95/p99 and counts by outcome in the notebook. These are new metrics,
not the old Buildx histogram from earlier revisions of this PR.

For the startup SLI, the threshold is **strictly less than five seconds**.
Generate two COUNT metrics using the same base filter above. APM duration is in
nanoseconds, so five seconds is `5000000000`:

- `ci.buildx.startup.good`: `@buildx.startup.outcome:first_progress @duration:<5000000000`
- `ci.buildx.startup.bad`: `((@buildx.startup.outcome:first_progress @duration:>=5000000000) OR @buildx.startup.outcome:(error OR canceled OR deadline_exceeded))`

Use the good and bad counts in a metric-based SLO:
`100 * good / (good + bad)`, aggregating both counters with `sum` and
`.as_count()`. Exclude `completed_without_progress` from both;
graph it separately as a coverage diagnostic. A quick initialization failure is
bad even when its duration is below five seconds. Canceled attempts are bad under this
policy. Errors may include user configuration errors; this is startup experience,
not an infrastructure-only failure classifier. Select the objective percentage
and time window separately; the five-second event threshold does not select
an objective percentage.

All durations and outcomes are exported, rather than only a precomputed
five-second bucket. The threshold, cancellation policy, objective percentage and
evaluation window can therefore change in Datadog without another Buildx release.
Use the same population for good and bad; do not divide these counts by the
unrelated `buildkit.builds` population or by the number of CI jobs. One CI job can
run several Buildx commands.

Span-based metrics use ingested spans, while ordinary notebook APM queries use
indexed spans. Verify ingestion/filtering and export coverage before presenting
the SLO as fleet-wide. Abruptly killed clients and permanently hung commands may
never export a completed startup span. A non-reporting client is not a successful
start. No Buildx-only patch can guarantee observation after SIGKILL; runner-side
completion evidence would be needed to account for those attempts.

Before calling this a production SLO, verify the SDK sampler, OTLP receiver and
Datadog ingestion rules retain both successful and failed startup spans. Ordinary
index retention is not enough for missing ingested spans. Compare the new-version
startup counts and CI invocation evidence, and monitor `completed_without_progress`
and missing coverage separately. SLO configuration is server-side; this coverage
check does not require another client instrumentation change.

References: [span-based metrics](https://docs.datadoghq.com/tracing/trace_pipeline/generate_metrics/),
[metric SLOs](https://docs.datadoghq.com/service_level_objectives/metric/).

## Local validation

With a localhost OTLP/gRPC collector, both plugin and standalone clients use the
existing trace exporter:

```sh
OTEL_TRACES_EXPORTER=otlp OTEL_EXPORTER_OTLP_PROTOCOL=grpc \
  OTEL_EXPORTER_OTLP_ENDPOINT=http://127.0.0.1:4317 \
  docker buildx build --builder your-local-builder --progress=plain .
```

A nonexistent builder must export one startup span with outcome `error` before
the command tracer shuts down. A normal or cached solve must end startup at first
progress, before the command completes. Multiple platforms must not duplicate it.
Test with `go test ./util/progress ./util/tracing ./commands ./build`.
`TestBuildStartupOTLPExport` receives real OTLP/gRPC requests and checks one
startup observation per invocation, early failures without a known driver,
fast/slow remote startup, cached progress, cancellation/deadline outcomes,
later build failures, resource identity and flushing before command exit.

This PR targets `v0.38.2-dd`, including existing CI tracing and worker-reselection
patches in the base branch. Its diff contains instrumentation, tests and this
document; no retry, worker-selection, transport or workflow changes. After review,
port the net change through Compute delivery. No release or deployment is
performed by this PR.
