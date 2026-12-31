/*
Copyright © 2026 AstroLab Software
*/
package cmd

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	hdfsclient "github.com/colinmarc/hdfs/v2"
	"github.com/spf13/cobra"
)

const (
	// Reported when a value could not be determined, e.g. a dataset that does
	// not exist yet.
	unknownCount = int64(-1)
	// Bound on one query of the production statistics, so that a slow API
	// cannot hang the report.
	prodAPITimeout = 30 * time.Second
)

var (
	balancePrefix        string
	balanceNight         string
	balanceRunStart      string
	balanceRunStop       string
	balanceSurveyServers string
	balanceSurveyTopic   string
	balanceNamenode      string
	balanceHdfsUser      string
	balanceProdAPI       string
)

// topicCount is the number of messages a filter topic received during one run
// window. truncated marks a lower bound: the window starts at or before the
// oldest message Kafka still retains, so older segments were purged.
type topicCount struct {
	topic     string
	count     int64
	truncated bool
}

// nightBalance is what entered and what left the broker for one observing
// night. consumed is also the number of alerts in the raw dataset (stream2raw
// filters nothing) and distributed the number in the science dataset, so the
// effect of the quality cuts reads directly between the two.
type nightBalance struct {
	night        string
	survey, late int64
	consumed     int64
	rawFiles     int64
	rawBytes     int64
	sciFiles     int64
	sciBytes     int64
	distributed  int64
	windowStart  time.Time
	windowEnd    time.Time
	perTopic     []topicCount
	// nil when the production statistics are not asked for or not available
	prod *prodStats
}

// getBalanceCmd represents the "get balance" command
var getBalanceCmd = &cobra.Command{
	Use:     "balance",
	Aliases: []string{"bal"},
	Short:   "Report what entered and what left the fink-broker, per observing night",
	Long: `Report, for each observing night, the number of alerts consumed from the
survey Kafka cluster, the size of the raw and science datasets on HDFS, and the
number of messages pushed to each distribution topic.

Counts are read from the sources of truth, so no Spark job is needed:
  - consumed alerts come from the offsets recorded in the stream2raw checkpoint
  - distributed alerts come from the Kafka offsets of the distribution topics,
    read with the native Kafka client (--kafka-bootstrap, --kafka-protocol,
    --topic-prefix, credentials in KAFKA_SASL_USERNAME / KAFKA_SASL_PASSWORD)

Requires an HDFS-backed deployment. The checkpoint and datasets are read from HDFS,
by connecting to the NameNode(s) given with --namenode (RPC port) and to the
DataNodes, whether HDFS runs in the cluster or outside it. The command must
run where both are reachable, typically in a pod of the cluster. A broker
storing its datasets on S3 has no HDFS to read and the command fails.

Columns:
  NIGHT      observing night (YYYYMMDD), one row per night found under
             <prefix>/raw
  SURVEY     alerts produced on the survey topics for the night
  LATE       alerts at or after --run-stop. Both survey counts show "-" for
             nights no longer retained on the survey cluster.
  IN(kafka)  alerts stream2raw actually read from the survey Kafka cluster.
             Taken from the last *committed* batch of its checkpoint, not from
             the offsets directory: Spark records the offsets a batch is
             planned to reach before processing it, so a run dying on its first
             batch would otherwise look complete. The survey opens a fresh
             topic every night, so the run starts at offset 0 and that end
             offset is the count.
  RAW(f)     number of parquet files written by stream2raw
  RAW        total size of those files
  SCI(f)     number of parquet files written by raw2science
  SCI        total size of those files
  DISTRIB    science alerts pushed by the distribution job, read from the end
             offset of the per-night counting topic <topic-prefix>ztf_<night>, which
             receives every science alert once. The end offset is cumulative:
             a night distributed twice (e.g. replayed) counts twice. The
             <topic-prefix>*_ztf filter topics are reported separately, per run window.

With --prod-api, three more columns compare each night with the statistics
of the production broker (POST <url>/api/v1/statistics):
  PROD(raw)  alerts the production received, to compare with IN(kafka)
  PROD(sci)  alerts the production kept as science, to compare with DISTRIB
  CHECK      OK when both pairs are equal, else the signed gap of each one
             (e.g. "sci -66292"); n/a when the API has no statistics for the
             night (yet) or does not answer, which never fails the report.

IN(kafka) and DISTRIB are the two ends of the broker and the only pair that
compares directly -- hence the TOTAL line summing just those two. The file
counts in between are micro-batch artefacts, not alert counts: raw2science
starts after stream2raw and flushes at its own pace, so fewer SCI files than
RAW files means nothing about how many alerts got through.`,
	Run: func(cmd *cobra.Command, args []string) {
		window, err := parseRunWindow(balanceRunStart, balanceRunStop)
		cobra.CheckErr(err)
		reader, err := newNativeReader(strings.Split(balanceNamenode, ","), balanceHdfsUser)
		cobra.CheckErr(err)
		defer reader.close()

		kafkaCfg := kafkaConfigFromFlags()
		cobra.CheckErr(kafkaCfg.validate())
		kafka, err := newKafkaClient(kafkaCfg)
		cobra.CheckErr(err)
		defer kafka.close()

		survey := kafka
		if balanceSurveyServers != "" {
			// A public survey cluster must not receive the broker's credentials.
			survey, err = newKafkaClient(kafkaConfig{
				bootstrap: balanceSurveyServers, protocol: "PLAINTEXT", prefix: kafkaCfg.prefix,
			})
			cobra.CheckErr(err)
			defer survey.close()
		}
		reporter := &balanceReporter{
			hdfs: reader, prefix: balancePrefix, window: window,
			kafka: kafka, topicPrefix: kafkaCfg.prefix,
			survey: survey, surveyTopic: balanceSurveyTopic,
		}

		nights := []string{balanceNight}
		if balanceNight == "" {
			nights, err = reporter.nights()
			cobra.CheckErr(err)
		}
		if len(nights) == 0 {
			printNoNight(os.Stdout, reporter.prefix)
			return
		}

		balances := make([]nightBalance, 0, len(nights))
		for _, night := range nights {
			balance, err := reporter.balance(night)
			cobra.CheckErr(err)
			balances = append(balances, balance)
		}

		if balanceProdAPI != "" {
			addProdStats(balances, &http.Client{Timeout: prodAPITimeout}, balanceProdAPI)
		}

		printReport(os.Stdout, balances, reporter.prefix, balanceProdAPI != "")
	},
}

func init() {
	getCmd.AddCommand(getBalanceCmd)

	getBalanceCmd.Flags().StringVar(&balancePrefix, "prefix", "/user/185",
		"HDFS path prefix holding the raw and science datasets")
	getBalanceCmd.Flags().StringVar(&balanceNight, "night", "",
		"Observing night (YYYYMMDD). Default: every night found under <prefix>/raw")
	getBalanceCmd.Flags().StringVar(&balanceRunStart, "run-start", "36:00",
		"Run start as HH:MM since the observing night at 00:00 UTC (hours may exceed 24)")
	getBalanceCmd.Flags().StringVar(&balanceRunStop, "run-stop", "60:00",
		"Run stop as HH:MM since the observing night at 00:00 UTC (hours may exceed 24)")
	getBalanceCmd.Flags().StringVar(&balanceSurveyServers, "survey-servers", "",
		"Survey Kafka bootstrap servers (PLAINTEXT). Default: use the configured Kafka cluster")
	getBalanceCmd.Flags().StringVar(&balanceSurveyTopic, "survey-topic", "ztf_{night}.*",
		"Survey topic regular expression, with {night} replaced by YYYYMMDD")
	getBalanceCmd.Flags().StringVar(&balanceNamenode, "namenode", "",
		"NameNode RPC address(es) to read HDFS from, host:port[,host:port] for HA")
	cobra.CheckErr(getBalanceCmd.MarkFlagRequired("namenode"))
	getBalanceCmd.Flags().StringVar(&balanceHdfsUser, "hdfs-user", defaultHdfsUser(),
		"HDFS user to act as. Default: $HADOOP_USER_NAME, else 185 (the Spark containers uid)")
	getBalanceCmd.Flags().StringVar(&balanceProdAPI, "prod-api", "",
		"Fink API of the production broker, e.g. https://api.ztf.fink-portal.org, to compare each night with. Default: no comparison")
}

// defaultHdfsUser mirrors the Hadoop client: $HADOOP_USER_NAME when set, else
// 185, the uid of the Spark containers, which have no passwd entry and so
// present it literally as their user name.
func defaultHdfsUser() string {
	if user := os.Getenv("HADOOP_USER_NAME"); user != "" {
		return user
	}
	return "185"
}

// hdfsReader reads the datasets of a report. It lets the report logic be
// tested against an in-memory HDFS.
type hdfsReader interface {
	// list returns the base names of the entries of a directory.
	list(dir string) ([]string, error)
	// count returns the number of files and the size in bytes under a path.
	count(path string) (int64, int64, error)
	// cat returns the content of a file.
	cat(path string) (string, error)
	close()
}

// hdfsDialTimeout bounds each connection to the NameNode and the DataNodes, so
// that an unreachable HDFS fails the report instead of hanging it.
const hdfsDialTimeout = 10 * time.Second

// nativeReader talks to the NameNode RPC port and reads files from the
// DataNodes. DataNodes are reached by the IP the NameNode reports, as their
// host names often do not resolve outside the HDFS cluster.
type nativeReader struct {
	client *hdfsclient.Client
}

func newNativeReader(addresses []string, user string) (*nativeReader, error) {
	dialer := &net.Dialer{Timeout: hdfsDialTimeout, KeepAlive: 30 * time.Second}

	client, err := hdfsclient.NewClient(hdfsclient.ClientOptions{
		Addresses:           addresses,
		User:                user,
		UseDatanodeHostname: false,
		NamenodeDialFunc:    dialer.DialContext,
		DatanodeDialFunc:    dialer.DialContext,
	})
	if err != nil {
		return nil, fmt.Errorf("unable to connect to the NameNode %s: %w", strings.Join(addresses, ","), err)
	}
	return &nativeReader{client: client}, nil
}

func (r *nativeReader) list(dir string) ([]string, error) {
	entries, err := r.client.ReadDir(dir)
	if err != nil {
		return nil, err
	}

	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names, nil
}

func (r *nativeReader) count(dataPath string) (int64, int64, error) {
	summary, err := r.client.GetContentSummary(dataPath)
	if err != nil {
		return unknownCount, unknownCount, err
	}
	return int64(summary.FileCount()), summary.Size(), nil
}

func (r *nativeReader) cat(filePath string) (string, error) {
	content, err := r.client.ReadFile(filePath)
	if err != nil {
		return "", err
	}
	return string(content), nil
}

func (r *nativeReader) close() {
	r.client.Close()
}

// balanceReporter holds the sources the report is collected from. They are
// resolved once, as a report runs one command per night and per dataset.
type balanceReporter struct {
	prefix string
	window runWindow
	hdfs   hdfsReader
	kafka  kafkaClient
	// topicPrefix is the prefix of the distribution topics, e.g. fink_
	topicPrefix string
	survey      kafkaClient
	surveyTopic string
}

// nights returns every observing night present in the raw dataset.
func (r *balanceReporter) nights() ([]string, error) {
	names, err := r.hdfs.list(path.Join(r.prefix, "raw"))
	if errors.Is(err, os.ErrNotExist) {
		// No run has written anything yet, e.g. on a fresh deployment
		slog.Info("no raw dataset yet", "path", path.Join(r.prefix, "raw"))
		return []string{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("unable to list nights under %s/raw: %w", r.prefix, err)
	}

	nights := make([]string, 0)
	for _, name := range names {
		if _, err := time.Parse("20060102", name); err == nil {
			nights = append(nights, name)
		}
	}
	sort.Strings(nights)
	return nights, nil
}

func (r *balanceReporter) balance(night string) (nightBalance, error) {
	start, end, err := r.window.bounds(night)
	if err != nil {
		return nightBalance{}, err
	}

	// Kafka is queried first: when it is unreachable, the run fails after a
	// single timeout.
	perTopic, err := r.filterCounts(start, end)
	if err != nil {
		return nightBalance{}, err
	}

	survey, late, err := r.surveyCounts(night, end)
	if err != nil {
		return nightBalance{}, fmt.Errorf("unable to read survey counts for %s: %w", night, err)
	}

	balance := nightBalance{
		survey: survey, late: late,
		night:       night,
		consumed:    r.consumed(night),
		distributed: r.distributed(night),
		windowStart: start,
		windowEnd:   end,
		perTopic:    perTopic,
	}
	balance.rawFiles, balance.rawBytes = r.dataset(path.Join(r.prefix, "raw", night))
	balance.sciFiles, balance.sciBytes = r.dataset(path.Join(r.prefix, "science", night))
	return balance, nil
}

// consumed returns the number of alerts stream2raw read from the survey Kafka
// cluster, taken from the last committed batch of its checkpoint. The survey
// opens a fresh topic every night, so the run starts at offset 0 and the end
// offset of that batch is the number of alerts consumed.
//
// The offsets directory is not enough on its own: Spark writes the offsets a
// batch is *planned* to reach before processing it, so a run that dies on its
// first batch still leaves a full-looking offsets file. Only a batch with a
// matching commit was actually processed.
func (r *balanceReporter) consumed(night string) int64 {
	checkpoint := path.Join(r.prefix, "raw_checkpoint", night)

	commits, err := r.hdfs.list(path.Join(checkpoint, "commits"))
	if err != nil {
		slog.Debug("no stream2raw checkpoint", "night", night, "path", checkpoint)
		return unknownCount
	}

	last := lastBatch(commits)
	if last == "" {
		slog.Debug("no committed batch", "night", night, "path", checkpoint)
		return unknownCount
	}

	content, err := r.hdfs.cat(path.Join(checkpoint, "offsets", last))
	if err != nil {
		slog.Debug("unable to read checkpoint batch", "night", night, "batch", last)
		return unknownCount
	}

	total, err := parseCheckpointOffsets(content)
	if err != nil {
		slog.Debug("unable to parse checkpoint batch", "night", night, "batch", last, "error", err)
		return unknownCount
	}
	return total
}

// dataset returns the number of files and the size in bytes of a dataset.
func (r *balanceReporter) dataset(dataPath string) (int64, int64) {
	files, bytes, err := r.hdfs.count(dataPath)
	if err != nil {
		slog.Debug("no such dataset", "path", dataPath, "error", err)
		return unknownCount, unknownCount
	}
	return files, bytes
}

// distributed returns the number of science alerts pushed to the per-night
// counting topic, unknownCount when that topic does not exist or when any of
// its partitions could not be read.
func (r *balanceReporter) distributed(night string) int64 {
	topic := countingTopic(r.topicPrefix, night)

	ctx, cancel := context.WithTimeout(context.Background(), kafkaTimeout)
	defer cancel()
	topics, err := r.kafka.topics(ctx)
	if err != nil || !slices.Contains(topics, topic) {
		slog.Debug("no counting topic", "night", night, "topic", topic, "error", err)
		return unknownCount
	}

	ctx, cancel = context.WithTimeout(context.Background(), kafkaTimeout)
	defer cancel()
	offsets, err := r.kafka.offsets(ctx, []string{topic}, offsetSpec{latest: true})
	if err != nil {
		slog.Debug("unable to read the counting topic", "topic", topic, "error", err)
		return unknownCount
	}

	total := int64(0)
	found := false
	for key, offset := range offsets {
		if strings.HasSuffix(key, ":-1") {
			continue
		}
		if offset == unknownCount {
			// A partition that did not answer: the sum would be a lower bound.
			return unknownCount
		}
		total += offset
		found = true
	}
	if !found {
		return unknownCount
	}
	return total
}

// filterCounts returns the number of messages each filter topic received during
// the run window.
func (r *balanceReporter) filterCounts(start time.Time, end time.Time) ([]topicCount, error) {
	ctx, cancel := context.WithTimeout(context.Background(), kafkaTimeout)
	defer cancel()
	all, err := r.kafka.topics(ctx)
	if err != nil {
		return nil, fmt.Errorf("unable to list the Kafka topics: %w", err)
	}
	topics := filterTopics(r.topicPrefix, all)
	if len(topics) == 0 {
		// No filter topic yet, e.g. before the broker distributes its first
		// alert: there is no offset, not an error.
		slog.Info("no Kafka filter topic available yet", "prefix", r.topicPrefix)
		return nil, nil
	}

	read := func(spec offsetSpec) (map[string]int64, error) {
		ctx, cancel := context.WithTimeout(context.Background(), kafkaTimeout)
		defer cancel()
		return r.kafka.offsets(ctx, topics, spec)
	}

	hwm, err := read(offsetSpec{latest: true})
	if err != nil {
		return nil, fmt.Errorf("unable to read the offsets of the filter topics: %w", err)
	}
	earliest, err := read(offsetSpec{earliest: true})
	if err != nil {
		return nil, err
	}
	startOffsets, err := read(offsetSpec{afterMilli: start.UnixMilli()})
	if err != nil {
		return nil, err
	}
	endOffsets, err := read(offsetSpec{afterMilli: end.UnixMilli()})
	if err != nil {
		return nil, err
	}

	return computeDeltas(hwm, earliest, startOffsets, endOffsets), nil
}

// Both bounds are relative to midnight UTC of the observing night, including
// when a deployment processes a previous night.
type runWindow struct {
	start, stop time.Duration
}

var runTimePattern = regexp.MustCompile(`^([0-9]{2,}):([0-5][0-9])$`)

func parseRunWindow(start, stop string) (runWindow, error) {
	parse := func(s string) (time.Duration, error) {
		m := runTimePattern.FindStringSubmatch(s)
		if m == nil {
			return 0, fmt.Errorf("invalid run time %q, expected HH:MM", s)
		}
		return time.ParseDuration(m[1] + "h" + m[2] + "m")
	}
	from, err := parse(start)
	if err != nil {
		return runWindow{}, err
	}
	to, err := parse(stop)
	if err != nil {
		return runWindow{}, err
	}
	if to <= from {
		return runWindow{}, errors.New("--run-stop must be later than --run-start")
	}
	return runWindow{from, to}, nil
}

func (w runWindow) bounds(night string) (time.Time, time.Time, error) {
	day, err := time.Parse("20060102", night)
	if err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("invalid night %q, expected YYYYMMDD: %w", night, err)
	}
	return day.Add(w.start), day.Add(w.stop), nil
}

// surveyCounts sums end offsets of the night's fresh topics. A partition
// without a record at or after stop contributes nothing to the late count.
func (r *balanceReporter) surveyCounts(night string, stop time.Time) (int64, int64, error) {
	pattern, err := regexp.Compile("^(" + strings.ReplaceAll(r.surveyTopic, "{night}", night) + ")$")
	if err != nil {
		return 0, 0, fmt.Errorf("invalid --survey-topic: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), kafkaTimeout)
	defer cancel()
	all, err := r.survey.topics(ctx)
	if err != nil {
		return 0, 0, err
	}
	var topics []string
	for _, topic := range all {
		if pattern.MatchString(topic) {
			topics = append(topics, topic)
		}
	}
	if len(topics) == 0 {
		return unknownCount, unknownCount, nil
	}
	end, err := r.survey.offsets(ctx, topics, offsetSpec{latest: true})
	if err != nil {
		return 0, 0, err
	}
	if len(end) == 0 {
		return unknownCount, unknownCount, nil
	}
	atStop, err := r.survey.offsets(ctx, topics, offsetSpec{afterMilli: stop.UnixMilli()})
	if err != nil {
		return 0, 0, err
	}
	var total, late int64
	for key, high := range end {
		if high == unknownCount {
			return unknownCount, unknownCount, nil
		}
		total += high
		// New records may have arrived since the high watermark was read.
		from := resolveOffset(atStop, key, high)
		if from < high {
			late += high - from
		}
	}
	return total, late, nil
}

// lastBatch returns the highest numbered batch of a checkpoint offsets
// directory, which holds the offsets reached by the query.
func lastBatch(names []string) string {
	last := ""
	highest := int64(-1)

	for _, name := range names {
		batch, err := strconv.ParseInt(name, 10, 64)
		if err != nil || batch <= highest {
			continue
		}
		highest = batch
		last = name
	}
	return last
}

// parseCheckpointOffsets sums the Kafka offsets recorded in a Spark structured
// streaming offsets file. The file holds one JSON object per line: only the one
// mapping topic -> {partition: offset} is a source offset, the others are
// metadata (watermark, configuration) and fail to unmarshal into that shape.
func parseCheckpointOffsets(content string) (int64, error) {
	total := unknownCount

	scanner := bufio.NewScanner(strings.NewReader(content))
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(line, "{") {
			continue
		}

		var sourceOffsets map[string]map[string]int64
		if err := json.Unmarshal([]byte(line), &sourceOffsets); err != nil {
			continue
		}

		for _, partitions := range sourceOffsets {
			for _, offset := range partitions {
				if total == unknownCount {
					total = 0
				}
				total += offset
			}
		}
	}

	if err := scanner.Err(); err != nil {
		return unknownCount, err
	}
	return total, nil
}

// computeDeltas returns, per topic, the number of messages produced between the
// two bounds. A bound that is missing or unknown falls back to the high
// watermark, meaning everything was produced before it. A topic is flagged
// truncated when its start bound sits at or before the oldest retained message:
// the count is then a lower bound, Kafka having purged the older segments.
func computeDeltas(hwm map[string]int64, earliest map[string]int64,
	start map[string]int64, end map[string]int64) []topicCount {

	totals := make(map[string]int64)
	truncated := make(map[string]bool)

	for key, high := range hwm {
		separator := strings.LastIndex(key, ":")
		if separator < 0 {
			continue
		}
		topic := key[:separator]

		from := resolveOffset(start, key, high)
		to := resolveOffset(end, key, high)
		delta := to - from
		if delta < 0 {
			delta = 0
		}

		totals[topic] += delta
		if low, ok := earliest[key]; ok && low > 0 && from <= low {
			truncated[topic] = true
		}
	}

	counts := make([]topicCount, 0, len(totals))
	for topic, count := range totals {
		counts = append(counts, topicCount{topic: topic, count: count, truncated: truncated[topic]})
	}
	sort.Slice(counts, func(i, j int) bool { return counts[i].topic < counts[j].topic })
	return counts
}

func resolveOffset(offsets map[string]int64, key string, fallback int64) int64 {
	offset, found := offsets[key]
	if !found || offset == unknownCount {
		return fallback
	}
	return offset
}

// prodStats holds the counts the production broker publishes for a night:
// the alerts it received and those it kept as science.
type prodStats struct {
	raw int64
	sci int64
}

// fetchProdStats reads the statistics of a night from the Fink API of the
// production broker. A night it does not know (yet) is an error, as are an
// HTTP error and a timeout of the client.
func fetchProdStats(client *http.Client, baseURL string, night string) (prodStats, error) {
	url := strings.TrimRight(baseURL, "/") + "/api/v1/statistics"
	query := fmt.Sprintf(`{"date": %q}`, night)
	resp, err := client.Post(url, "application/json", strings.NewReader(query))
	if err != nil {
		return prodStats{}, fmt.Errorf("query %s for night %s: %w", url, night, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return prodStats{}, fmt.Errorf("query %s for night %s: HTTP %d", url, night, resp.StatusCode)
	}

	// The basic counts are strings, the class counts numbers: read both as
	// text, without the float rounding of a plain number decoding.
	var rows []map[string]any
	decoder := json.NewDecoder(resp.Body)
	decoder.UseNumber()
	if err := decoder.Decode(&rows); err != nil {
		return prodStats{}, fmt.Errorf("decode the statistics of night %s: %w", night, err)
	}
	if len(rows) == 0 {
		return prodStats{}, fmt.Errorf("no production statistics for night %s", night)
	}

	stats := prodStats{}
	for key, value := range map[string]*int64{"basic:raw": &stats.raw, "basic:sci": &stats.sci} {
		count, err := strconv.ParseInt(fmt.Sprint(rows[0][key]), 10, 64)
		if err != nil {
			return prodStats{}, fmt.Errorf("invalid %s for night %s: %w", key, night, err)
		}
		*value = count
	}
	return stats, nil
}

// formatCheck compares the two ends of the broker with the production ones:
// IN(kafka) with the alerts the production received, DISTRIB with those it
// kept as science. It reads OK, or the signed gap of each differing pair.
func formatCheck(consumed int64, distributed int64, prod *prodStats) string {
	if prod == nil {
		return "n/a"
	}

	gaps := []string{}
	for _, pair := range []struct {
		name  string
		value int64
		prod  int64
	}{{"raw", consumed, prod.raw}, {"sci", distributed, prod.sci}} {
		switch {
		case pair.value == unknownCount:
			gaps = append(gaps, pair.name+" n/a")
		case pair.value != pair.prod:
			gaps = append(gaps, fmt.Sprintf("%s %+d", pair.name, pair.value-pair.prod))
		}
	}
	if len(gaps) == 0 {
		return "OK"
	}
	return strings.Join(gaps, " ")
}

// addProdStats sets the production statistics of each night. A night the API
// cannot give, whatever the reason, keeps none: the report never fails
// because of the production.
func addProdStats(balances []nightBalance, client *http.Client, baseURL string) {
	for i := range balances {
		stats, err := fetchProdStats(client, baseURL, balances[i].night)
		if err != nil {
			slog.Warn("no production statistics", "night", balances[i].night, "error", err)
			continue
		}
		balances[i].prod = &stats
	}
}

// balanceVerdict is the machine-readable line closing the balance table,
// read by the fink-broker e2e checks: "ok" when alerts went through both ends
// of the broker, "empty" otherwise (the jobs may still be warming up). It is a
// snapshot of when the report ran, and leaves the exit code unchanged.
func balanceVerdict(consumed int64, distributed int64) string {
	state := "empty"
	if consumed > 0 && distributed > 0 {
		state = "ok"
	}
	return fmt.Sprintf("BALANCE: %s consumed=%d distributed=%d", state, consumed, distributed)
}

// printNoNight reports a prefix without any observing night yet.
func printNoNight(w io.Writer, prefix string) {
	fmt.Fprintf(w, "No observing night under %s/raw yet\n", prefix)
	fmt.Fprintln(w, balanceVerdict(0, 0))
}

func printReport(w io.Writer, balances []nightBalance, prefix string, withProd bool) {
	fmt.Fprintf(w, "Balance per observing night -- prefix %s\n\n", prefix)

	table := tabwriter.NewWriter(w, 0, 0, 2, ' ', tabwriter.AlignRight)
	header := "NIGHT\tSURVEY\tIN(kafka)\tLATE\tRAW(f)\tRAW\tSCI(f)\tSCI\tDISTRIB\t"
	if withProd {
		header += "PROD(raw)\tPROD(sci)\tCHECK\t"
	}
	fmt.Fprintln(table, header)

	totalConsumed, totalDistributed := int64(0), int64(0)
	for _, balance := range balances {
		fmt.Fprintf(table, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t",
			balance.night,
			formatSurvey(balance.survey), formatCount(balance.consumed), formatSurvey(balance.late),
			formatCount(balance.rawFiles), formatBytes(balance.rawBytes),
			formatCount(balance.sciFiles), formatBytes(balance.sciBytes),
			formatCount(balance.distributed))
		if withProd {
			prodRaw, prodSci := unknownCount, unknownCount
			if balance.prod != nil {
				prodRaw, prodSci = balance.prod.raw, balance.prod.sci
			}
			fmt.Fprintf(table, "%s\t%s\t%s\t",
				formatCount(prodRaw), formatCount(prodSci),
				formatCheck(balance.consumed, balance.distributed, balance.prod))
		}
		fmt.Fprintln(table)

		if balance.consumed != unknownCount {
			totalConsumed += balance.consumed
		}
		if balance.distributed != unknownCount {
			totalDistributed += balance.distributed
		}
	}

	fmt.Fprintf(table, "TOTAL\t\t%d\t\t\t\t\t\t%d\t\n", totalConsumed, totalDistributed)
	table.Flush()
	fmt.Fprintln(w, balanceVerdict(totalConsumed, totalDistributed))

	fmt.Fprintln(w, "\nDistribution per filter topic, per run window")

	for _, balance := range balances {
		fmt.Fprintf(w, "\n  %s  [%s -> %s]\n", balance.night,
			balance.windowStart.Format("2006-01-02T15:04Z"),
			balance.windowEnd.Format("2006-01-02T15:04Z"))

		for _, count := range balance.perTopic {
			mark := ""
			if count.truncated {
				mark = "  ~"
			}
			fmt.Fprintf(w, "    %-50s %10d%s\n", count.topic, count.count, mark)
		}
	}

	fmt.Fprintln(w, "\n  ~ = window starts at or before the oldest retained message:")
	fmt.Fprintln(w, "      undercount, the segments were purged by the Kafka retention")
}

func formatSurvey(value int64) string {
	if value == unknownCount {
		return "-"
	}
	return formatCount(value)
}

func formatCount(value int64) string {
	if value == unknownCount {
		return "n/a"
	}
	return strconv.FormatInt(value, 10)
}

func formatBytes(value int64) string {
	if value == unknownCount {
		return "n/a"
	}

	const unit = int64(1024)
	if value < unit {
		return fmt.Sprintf("%dB", value)
	}

	div, exp := unit, 0
	for size := value / unit; size >= unit; size /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f%ciB", float64(value)/float64(div), "KMGTPE"[exp])
}
