
# finkctl
CLI tool for managing fink.

Kafka is read natively, no Kubernetes access is needed. Settings, as flags or
environment: `--kafka-bootstrap`/`KAFKA_BOOTSTRAP`,
`--kafka-protocol`/`KAFKA_SECURITY_PROTOCOL`,
`--topic-prefix`/`KAFKA_TOPIC_PREFIX`, and for SASL `KAFKA_SASL_USERNAME` and
`KAFKA_SASL_PASSWORD`.

To access documentation, run `finkctl -h`.

## Installation

go 1.27+ is required.

`go install github.com/astrolabsoftware/finkctl/v3@<release_tag>`
