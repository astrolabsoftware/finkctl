package cmd

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kfake"
	"github.com/twmb/franz-go/pkg/kgo"
)

func newFakeCluster(t *testing.T, opts ...kfake.Opt) string {
	t.Helper()
	c, err := kfake.NewCluster(append([]kfake.Opt{kfake.NumBrokers(1)}, opts...)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	return c.ListenAddrs()[0]
}

func testCtx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func plaintextClient(t *testing.T, addr string) kafkaClient {
	t.Helper()
	c, err := newKafkaClient(kafkaConfig{protocol: "PLAINTEXT", bootstrap: addr, prefix: "fink_"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.close)
	return c
}

// produce writes one record per timestamp on partition 0 of topic.
func produce(t *testing.T, addr, topic string, stamps []time.Time) {
	t.Helper()
	cl, err := kgo.NewClient(kgo.SeedBrokers(addr), kgo.RecordPartitioner(kgo.ManualPartitioner()))
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()
	for _, ts := range stamps {
		r := &kgo.Record{Topic: topic, Partition: 0, Value: []byte("v"), Timestamp: ts}
		if err := cl.ProduceSync(testCtx(t), r).FirstErr(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestFakeTopics(t *testing.T) {
	addr := newFakeCluster(t, kfake.SeedTopics(1, "fink_b", "fink_a"))
	got, err := plaintextClient(t, addr).topics(testCtx(t))
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"fink_a", "fink_b"}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestFakeOffsets(t *testing.T) {
	addr := newFakeCluster(t, kfake.SeedTopics(1, "fink_t", "fink_empty"))
	base := time.UnixMilli(1_700_000_000_000)
	produce(t, addr, "fink_t", []time.Time{base, base.Add(time.Hour), base.Add(2 * time.Hour)})
	c := plaintextClient(t, addr)
	ctx := testCtx(t)
	topics := []string{"fink_t", "fink_empty"}

	cases := []struct {
		name string
		spec offsetSpec
		want map[string]int64
	}{
		{"latest", offsetSpec{latest: true}, map[string]int64{"fink_t:0": 3, "fink_empty:0": 0}},
		{"earliest", offsetSpec{earliest: true}, map[string]int64{"fink_t:0": 0, "fink_empty:0": 0}},
		{"after first", offsetSpec{afterMilli: base.Add(time.Minute).UnixMilli()}, map[string]int64{"fink_t:0": 1, "fink_empty:0": 0}},
		// kadm (kfake) answers the end offset, not -1, when no record is that recent.
		{"after last", offsetSpec{afterMilli: base.Add(3 * time.Hour).UnixMilli()}, map[string]int64{"fink_t:0": 3, "fink_empty:0": 0}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := c.offsets(ctx, topics, tc.spec)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}
}

// A missing topic is reported by kadm as a pseudo partition -1 with an error.
func TestFakeOffsetsUnknownTopic(t *testing.T) {
	addr := newFakeCluster(t)
	got, err := plaintextClient(t, addr).offsets(testCtx(t), []string{"nope"}, offsetSpec{latest: true})
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]int64{"nope:-1": unknownCount}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func saslCluster(t *testing.T) string {
	return newFakeCluster(t, kfake.EnableSASL(), kfake.Superuser("SCRAM-SHA-512", "fink", "good-pw"),
		kfake.SeedTopics(1, "fink_t"))
}

func TestFakeSaslScramSha512(t *testing.T) {
	addr := saslCluster(t)
	c, err := newKafkaClient(kafkaConfig{protocol: "SASL_PLAINTEXT", bootstrap: addr, prefix: "fink_", username: "fink", password: "good-pw"})
	if err != nil {
		t.Fatal(err)
	}
	defer c.close()
	got, err := c.topics(testCtx(t))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, []string{"fink_t"}) {
		t.Errorf("got %v", got)
	}
}

func TestFakeSaslWrongPassword(t *testing.T) {
	addr := saslCluster(t)
	c, err := newKafkaClient(kafkaConfig{protocol: "SASL_PLAINTEXT", bootstrap: addr, prefix: "fink_", username: "fink", password: "bad-pw-xyz"})
	if err != nil {
		t.Fatal(err)
	}
	defer c.close()
	_, err = c.topics(testCtx(t))
	if err == nil {
		t.Fatal("expected an authentication error")
	}
	if strings.Contains(err.Error(), "bad-pw-xyz") || strings.Contains(err.Error(), "good-pw") {
		t.Errorf("error leaks a password: %s", err)
	}
}

func TestGetFinkTopicsOnKfake(t *testing.T) {
	addr := newFakeCluster(t, kfake.SeedTopics(1, "fink_a_ztf", "k8s_fink_a_ztf", "sim_ztf_public_20261130"))
	got, err := getFinkTopics(testCtx(t), plaintextClient(t, addr), "k8s_fink_")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"k8s_fink_a_ztf"}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

// A comma-separated bootstrap list, as Kafka clients accept it, must connect.
func TestFakeBootstrapList(t *testing.T) {
	addr := newFakeCluster(t, kfake.SeedTopics(1, "fink_t"))
	c, err := newKafkaClient(kafkaConfig{protocol: "PLAINTEXT", bootstrap: addr + ", " + addr, prefix: "fink_"})
	if err != nil {
		t.Fatal(err)
	}
	defer c.close()
	got, err := c.topics(testCtx(t))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, []string{"fink_t"}) {
		t.Errorf("got %v", got)
	}
}
