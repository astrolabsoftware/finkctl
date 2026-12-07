package cmd

import (
	"context"
	"strings"
	"testing"
	"time"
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
	if err := (kafkaConfig{protocol: "PLAINTEXT", bootstrap: "h:1"}).validate(); err != nil {
		t.Fatalf("unexpected error: %s", err)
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
	c, err := newKafkaClient(kafkaConfig{protocol: "PLAINTEXT", bootstrap: "127.0.0.1:1"})
	if err != nil {
		t.Fatal(err)
	}
	defer c.close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	start := time.Now()
	if _, err := c.topics(ctx); err == nil {
		t.Fatal("expected an error")
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("took %s", d)
	}
}
