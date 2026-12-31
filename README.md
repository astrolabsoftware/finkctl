
# finkctl
CLI tool for managing fink.

Kafka is read natively, no Kubernetes access is needed. Settings, as flags or
environment: `--kafka-bootstrap`/`KAFKA_BOOTSTRAP`,
`--kafka-protocol`/`KAFKA_SECURITY_PROTOCOL`,
`--topic-prefix`/`KAFKA_TOPIC_PREFIX`, and for SASL `KAFKA_SASL_USERNAME` and
`KAFKA_SASL_PASSWORD`.

To access documentation, run `finkctl -h`.

## Nightly balance

`get balance` reports the survey total (SURVEY) and how many alerts arrived
at or after the run stopped (LATE). Compare `SURVEY - IN(kafka)` with LATE
to distinguish late alerts from a shortfall during processing. A dash means
the survey topic is unavailable, for example after retention expires.

Use `--run-start` and `--run-stop` instead of `--cron` and `--night-offset`.
Both are hours and minutes since 00:00 UTC on the observing night. For a live
run use `--run-start 00:01 --run-stop 20:00`. For 09:00 to 23:00 the following
day use `33:00` and `47:00`. The defaults of `36:00` and `60:00` preserve the
previous default window. Filter counts use these same bounds.

The survey uses the configured Kafka cluster unless `--survey-servers` selects
a separate plaintext cluster. Broker credentials stay on the original cluster.
`--survey-topic` matches full topic names and defaults to `ztf_{night}.*`,
with `{night}` replaced by the observing date in YYYYMMDD format.

## Installation

go 1.27+ is required.

`go install github.com/astrolabsoftware/finkctl/v3@<release_tag>`
