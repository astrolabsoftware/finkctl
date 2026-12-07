package cmd

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kerr"
)

func TestValidateSaslWithoutCredentials(t *testing.T) {
	err := kafkaConfig{protocol: "SASL_PLAINTEXT", bootstrap: "h:1"}.validate()
	if err == nil {
		t.Fatal("expected an error")
	}
	for _, v := range []string{"KAFKA_SASL_USERNAME", "KAFKA_SASL_PASSWORD"} {
		if !strings.Contains(err.Error(), v) {
			t.Errorf("error %q does not mention %s", err, v)
		}
	}
}

func TestValidatePlaintextNeedsNoCredentials(t *testing.T) {
	if err := (kafkaConfig{protocol: "PLAINTEXT", bootstrap: "h:1", prefix: "fink_"}).validate(); err != nil {
		t.Fatalf("unexpected error: %s", err)
	}
}

func TestValidateEmptyPrefix(t *testing.T) {
	err := kafkaConfig{protocol: "PLAINTEXT", bootstrap: "h:1"}.validate()
	if err == nil {
		t.Fatal("expected an error")
	}
	for _, v := range []string{"--topic-prefix", "KAFKA_TOPIC_PREFIX"} {
		if !strings.Contains(err.Error(), v) {
			t.Errorf("error %q does not mention %s", err, v)
		}
	}
}

func TestValidateUnknownProtocol(t *testing.T) {
	err := kafkaConfig{protocol: "SASL_SSL", bootstrap: "h:1"}.validate()
	if err == nil || !strings.Contains(err.Error(), "SASL_SSL") {
		t.Fatalf("expected an error naming SASL_SSL, got %v", err)
	}
}

func TestValidateErrorHidesPassword(t *testing.T) {
	for _, c := range []kafkaConfig{
		{protocol: "SASL_SSL", bootstrap: "h:1", password: "s3cr3t"},
		{protocol: "SASL_PLAINTEXT", bootstrap: "h:1", password: "s3cr3t"},
		{protocol: "PLAINTEXT", password: "s3cr3t"},
	} {
		err := c.validate()
		if err == nil {
			t.Fatalf("expected an error for %+v", c.protocol)
		}
		if strings.Contains(err.Error(), "s3cr3t") {
			t.Errorf("error leaks the password: %s", err)
		}
	}
}

func TestConfigEnvFallback(t *testing.T) {
	t.Setenv("KAFKA_TOPIC_PREFIX", "k8s_fink_")
	f := rootCmd.PersistentFlags().Lookup("topic-prefix")
	resetFlag := func() {
		_ = f.Value.Set(f.DefValue)
		f.Changed = false
	}
	resetFlag()
	t.Cleanup(resetFlag)

	if got := kafkaConfigFromFlags().prefix; got != "k8s_fink_" {
		t.Errorf("env fallback: got %q", got)
	}
	if err := rootCmd.PersistentFlags().Set("topic-prefix", "x_"); err != nil {
		t.Fatal(err)
	}
	if got := kafkaConfigFromFlags().prefix; got != "x_" {
		t.Errorf("flag must win over env: got %q", got)
	}
}

func TestConfigDefaults(t *testing.T) {
	for _, name := range []string{"kafka-bootstrap", "kafka-protocol", "topic-prefix"} {
		f := rootCmd.PersistentFlags().Lookup(name)
		resetFlag := func() {
			_ = f.Value.Set(f.DefValue)
			f.Changed = false
		}
		resetFlag()
		t.Cleanup(resetFlag)
	}
	t.Setenv("KAFKA_BOOTSTRAP", "")
	t.Setenv("KAFKA_SECURITY_PROTOCOL", "")
	t.Setenv("KAFKA_TOPIC_PREFIX", "")
	c := kafkaConfigFromFlags()
	if c.bootstrap != "kafka-cluster-kafka-external-bootstrap.kafka:9094" ||
		c.protocol != "SASL_PLAINTEXT" || c.prefix != "fink_" {
		t.Errorf("unexpected defaults: %s %s %s", c.bootstrap, c.protocol, c.prefix)
	}
}

func TestUnreachableKafkaFailsFast(t *testing.T) {
	c, err := newKafkaClient(kafkaConfig{protocol: "PLAINTEXT", bootstrap: "127.0.0.1:1", prefix: "fink_"})
	if err != nil {
		t.Fatal(err)
	}
	defer c.close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	start := time.Now()
	_, err = c.topics(ctx)
	if err == nil {
		t.Fatal("expected an error")
	}
	for _, want := range []string{"127.0.0.1:1", "PLAINTEXT"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %s", err, want)
		}
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("took %s", d)
	}
}

var mixedTopics = []string{
	"fink_early_sn_ztf",
	"fink_ztf_20261130",
	"k8s_fink_early_sn_ztf",
	"k8s_fink_ztf_20261130",
	"sim_ztf_public_20261130",
	"fink_x.y_ztf",
}

func sameTopics(got, want []string) bool {
	return strings.Join(got, ",") == strings.Join(want, ",")
}

func TestCountingTopic(t *testing.T) {
	if got := countingTopic("fink_", "20261130"); got != "fink_ztf_20261130" {
		t.Errorf("got %q", got)
	}
	if got := countingTopic("k8s_fink_", "20261130"); got != "k8s_fink_ztf_20261130" {
		t.Errorf("got %q", got)
	}
}

func TestFilterTopicsDefaultPrefix(t *testing.T) {
	want := []string{"fink_early_sn_ztf", "fink_x.y_ztf"}
	if got := filterTopics("fink_", mixedTopics); !sameTopics(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestFilterTopicsIjclabPrefix(t *testing.T) {
	want := []string{"k8s_fink_early_sn_ztf"}
	if got := filterTopics("k8s_fink_", mixedTopics); !sameTopics(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestFilterTopicsQuotesPrefix(t *testing.T) {
	if got := filterTopics("fink.", []string{"finkX_a_ztf"}); !sameTopics(got, nil) {
		t.Errorf("the dot must be literal, got %v", got)
	}
}

func TestFinkTopics(t *testing.T) {
	want := []string{"fink_early_sn_ztf", "fink_x.y_ztf", "fink_ztf_20261130"}
	if got := finkTopics("fink_", mixedTopics); !sameTopics(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	want = []string{"k8s_fink_early_sn_ztf", "k8s_fink_ztf_20261130"}
	if got := finkTopics("k8s_fink_", mixedTopics); !sameTopics(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestSeedBrokersSplitsList(t *testing.T) {
	got := seedBrokers(" b1:9092, b2:9092 ,,b3:9092")
	if want := []string{"b1:9092", "b2:9092", "b3:9092"}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestValidateBootstrapOnlyCommas(t *testing.T) {
	err := kafkaConfig{protocol: "PLAINTEXT", bootstrap: " , ", prefix: "fink_"}.validate()
	if err == nil || !strings.Contains(err.Error(), "bootstrap") {
		t.Fatalf("expected an empty bootstrap error, got %v", err)
	}
}

// A missing topic keeps the unknownCount sentinel; a real partition failure
// must not, or computeDeltas would replace it by the high watermark.
func TestCollectOffsets(t *testing.T) {
	ok := kadm.ListedOffsets{
		"t":    {0: {Topic: "t", Partition: 0, Offset: 5}, 1: {Topic: "t", Partition: 1, Offset: -1}},
		"nope": {-1: {Topic: "nope", Partition: -1, Offset: -1, Err: kerr.UnknownTopicOrPartition}},
	}
	got, err := collectOffsets(ok)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]int64{"t:0": 5, "t:1": unknownCount, "nope:-1": unknownCount}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}

	failed := kadm.ListedOffsets{
		"t": {0: {Topic: "t", Partition: 0, Offset: -1, Err: kerr.NotLeaderForPartition}},
	}
	if _, err := collectOffsets(failed); err == nil || !strings.Contains(err.Error(), "t:0") {
		t.Errorf("expected an error naming t:0, got %v", err)
	}
}
