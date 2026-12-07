package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/sasl/scram"
)

const (
	defaultKafkaBootstrap = "kafka-cluster-kafka-external-bootstrap.kafka:9094"
	defaultKafkaProtocol  = "SASL_PLAINTEXT"
	defaultTopicPrefix    = "fink_"

	envKafkaBootstrap = "KAFKA_BOOTSTRAP"
	envKafkaProtocol  = "KAFKA_SECURITY_PROTOCOL"
	envKafkaPrefix    = "KAFKA_TOPIC_PREFIX"
	envKafkaUsername  = "KAFKA_SASL_USERNAME"
	envKafkaPassword  = "KAFKA_SASL_PASSWORD"

	// kafkaTimeout bounds a whole Kafka request sequence.
	kafkaTimeout = 30 * time.Second
)

var (
	kafkaBootstrapFlag string
	kafkaProtocolFlag  string
	topicPrefixFlag    string
)

func init() {
	pf := rootCmd.PersistentFlags()
	pf.StringVar(&kafkaBootstrapFlag, "kafka-bootstrap", defaultKafkaBootstrap,
		"Kafka bootstrap server (env "+envKafkaBootstrap+")")
	pf.StringVar(&kafkaProtocolFlag, "kafka-protocol", defaultKafkaProtocol,
		"Kafka security protocol: PLAINTEXT or SASL_PLAINTEXT (env "+envKafkaProtocol+")")
	pf.StringVar(&topicPrefixFlag, "topic-prefix", defaultTopicPrefix,
		"Prefix of the distribution topics (env "+envKafkaPrefix+")")
}

// kafkaConfig holds the Kafka connection settings. Credentials only come from
// the environment and must never be logged nor put in an error message.
type kafkaConfig struct {
	bootstrap, protocol, prefix, username, password string
}

// flagOrEnv returns the flag value if set on the command line, else the
// environment variable if non-empty, else the flag default.
func flagOrEnv(cmd *cobra.Command, name, env string) string {
	f := cmd.PersistentFlags().Lookup(name)
	if f.Changed {
		return f.Value.String()
	}
	if v := os.Getenv(env); v != "" {
		return v
	}
	return f.DefValue
}

// kafkaConfigFromFlags builds the configuration: flag, then env, then default.
func kafkaConfigFromFlags() kafkaConfig {
	return kafkaConfig{
		bootstrap: flagOrEnv(rootCmd, "kafka-bootstrap", envKafkaBootstrap),
		protocol:  flagOrEnv(rootCmd, "kafka-protocol", envKafkaProtocol),
		prefix:    flagOrEnv(rootCmd, "topic-prefix", envKafkaPrefix),
		username:  os.Getenv(envKafkaUsername),
		password:  os.Getenv(envKafkaPassword),
	}
}

func (c kafkaConfig) validate() error {
	switch c.protocol {
	case "PLAINTEXT":
	case "SASL_PLAINTEXT":
		if c.username == "" || c.password == "" {
			return fmt.Errorf("protocol %s requires %s and %s to be set",
				c.protocol, envKafkaUsername, envKafkaPassword)
		}
	default:
		return fmt.Errorf("unsupported Kafka protocol %q: use PLAINTEXT or SASL_PLAINTEXT", c.protocol)
	}
	if len(seedBrokers(c.bootstrap)) == 0 {
		return fmt.Errorf("empty Kafka bootstrap server")
	}
	if c.prefix == "" {
		return fmt.Errorf("empty topic prefix: set --topic-prefix or %s", envKafkaPrefix)
	}
	return nil
}

// seedBrokers splits a comma-separated bootstrap list, as Kafka clients accept
// it, into the broker addresses kgo.SeedBrokers expects.
func seedBrokers(bootstrap string) []string {
	var res []string
	for _, b := range strings.Split(bootstrap, ",") {
		if b = strings.TrimSpace(b); b != "" {
			res = append(res, b)
		}
	}
	return res
}

// offsetSpec selects which offsets to read: exactly one field is set.
type offsetSpec struct {
	latest, earliest bool
	afterMilli       int64
}

type kafkaClient interface {
	topics(ctx context.Context) ([]string, error)
	// offsets returns keys "topic:partition"; unknownCount when the broker has
	// no offset or the topic does not exist. A partition failure is an error.
	offsets(ctx context.Context, topics []string, spec offsetSpec) (map[string]int64, error)
	close()
}

type kadmClient struct {
	cfg kafkaConfig
	cl  *kgo.Client
	adm *kadm.Client
}

func newKafkaClient(c kafkaConfig) (kafkaClient, error) {
	if err := c.validate(); err != nil {
		return nil, err
	}
	opts := []kgo.Opt{
		kgo.SeedBrokers(seedBrokers(c.bootstrap)...),
		kgo.DialTimeout(5 * time.Second),
		kgo.RetryTimeout(kafkaTimeout),
	}
	if c.protocol == "SASL_PLAINTEXT" {
		opts = append(opts, kgo.SASL(scram.Auth{User: c.username, Pass: c.password}.AsSha512Mechanism()))
	}
	cl, err := kgo.NewClient(opts...)
	if err != nil {
		return nil, fmt.Errorf("create Kafka client (bootstrap %s, protocol %s): %w",
			c.bootstrap, c.protocol, err)
	}
	return &kadmClient{cfg: c, cl: cl, adm: kadm.NewClient(cl)}, nil
}

func (k *kadmClient) wrap(op string, err error) error {
	return fmt.Errorf("%s (bootstrap %s, protocol %s): %w", op, k.cfg.bootstrap, k.cfg.protocol, err)
}

func (k *kadmClient) topics(ctx context.Context) ([]string, error) {
	details, err := k.adm.ListTopics(ctx)
	if err != nil {
		return nil, k.wrap("list topics", err)
	}
	names := make([]string, 0, len(details))
	for name, d := range details {
		if !d.IsInternal {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names, nil
}

func (k *kadmClient) offsets(ctx context.Context, topics []string, spec offsetSpec) (map[string]int64, error) {
	if len(topics) == 0 {
		// kadm lists every topic when given none.
		return map[string]int64{}, nil
	}
	var (
		lo  kadm.ListedOffsets
		err error
	)
	switch {
	case spec.latest:
		lo, err = k.adm.ListEndOffsets(ctx, topics...)
	case spec.earliest:
		lo, err = k.adm.ListStartOffsets(ctx, topics...)
	default:
		lo, err = k.adm.ListOffsetsAfterMilli(ctx, spec.afterMilli, topics...)
	}
	if err != nil {
		return nil, k.wrap("list offsets", err)
	}
	res, err := collectOffsets(lo)
	if err != nil {
		return nil, k.wrap("list offsets", err)
	}
	return res, nil
}

// collectOffsets maps the listed offsets by "topic:partition". A missing topic
// (reported by kadm as partition -1) and a missing offset give unknownCount;
// any other partition error fails, since computeDeltas would otherwise replace
// the failed bound by the high watermark and miscount the night.
func collectOffsets(lo kadm.ListedOffsets) (map[string]int64, error) {
	res := make(map[string]int64)
	var errs []error
	lo.Each(func(o kadm.ListedOffset) {
		key := o.Topic + ":" + strconv.Itoa(int(o.Partition))
		switch {
		case o.Err != nil && !errors.Is(o.Err, kerr.UnknownTopicOrPartition):
			errs = append(errs, fmt.Errorf("partition %s: %w", key, o.Err))
		case o.Err != nil || o.Offset < 0:
			res[key] = unknownCount
		default:
			res[key] = o.Offset
		}
	})
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return res, nil
}

func (k *kadmClient) close() { k.cl.Close() }

// countingTopic returns the name of the counting topic of a night for the
// distribution with the given topic prefix.
func countingTopic(prefix, night string) string {
	return prefix + "ztf_" + night
}

// filterTopics returns the sorted topics matching ^prefix.*_ztf$, where the
// prefix is matched literally.
func filterTopics(prefix string, topics []string) []string {
	re := regexp.MustCompile("^" + regexp.QuoteMeta(prefix) + ".*_ztf$")
	var res []string
	for _, t := range topics {
		if re.MatchString(t) {
			res = append(res, t)
		}
	}
	sort.Strings(res)
	return res
}

// finkTopics returns the sorted topics starting with the distribution prefix,
// so that a broker never selects the topics of another prefix.
func finkTopics(prefix string, topics []string) []string {
	var res []string
	for _, t := range topics {
		if strings.HasPrefix(t, prefix) {
			res = append(res, t)
		}
	}
	sort.Strings(res)
	return res
}
