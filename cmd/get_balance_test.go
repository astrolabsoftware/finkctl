package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/magiconair/properties/assert"
	"github.com/twmb/franz-go/pkg/kfake"
)

// A Spark structured streaming offsets file: a version marker, a metadata
// object, then the source offsets. Only the last line is a topic offset.
const checkpointBatch = `v1
{"batchWatermarkMs":0,"batchTimestampMs":1755511234567,"conf":{"spark.sql.streaming.join.stateFormatVersion":"2"}}
{"ztf_20260810_programid1":{"0":1841233,"1":1839902}}`

func TestParseCheckpointOffsets(t *testing.T) {
	total, err := parseCheckpointOffsets(checkpointBatch)
	if err != nil {
		t.Fatalf("unexpected error: %s", err)
	}
	assert.Equal(t, total, int64(3681135))
}

// A checkpoint holding no source offset must not be reported as zero alert.
func TestParseCheckpointOffsetsWithoutSource(t *testing.T) {
	total, err := parseCheckpointOffsets("v1\n{\"batchWatermarkMs\":0}")
	if err != nil {
		t.Fatalf("unexpected error: %s", err)
	}
	assert.Equal(t, total, unknownCount)
}

func TestLastBatch(t *testing.T) {
	// Batches are numbered, not zero-padded: they must be ordered numerically.
	assert.Equal(t, lastBatch([]string{"0", "9", "12"}), "12")
}

// A run that died before committing anything leaves an empty commits
// directory: no batch was processed, which must not read as zero alert.
func TestLastBatchWithoutCommit(t *testing.T) {
	assert.Equal(t, lastBatch([]string{}), "")
}

func TestComputeDeltas(t *testing.T) {
	hwm := map[string]int64{"fink_early_sn_candidates_ztf:0": 5000, "fink_sso_ztf_candidates_ztf:0": 120}
	earliest := map[string]int64{"fink_early_sn_candidates_ztf:0": 0, "fink_sso_ztf_candidates_ztf:0": 100}
	start := map[string]int64{"fink_early_sn_candidates_ztf:0": 1000, "fink_sso_ztf_candidates_ztf:0": 100}
	end := map[string]int64{"fink_early_sn_candidates_ztf:0": 1750, "fink_sso_ztf_candidates_ztf:0": 110}

	counts := computeDeltas(hwm, earliest, start, end)

	assert.Equal(t, counts, []topicCount{
		{topic: "fink_early_sn_candidates_ztf", count: 750, truncated: false},
		// Its window starts at the oldest retained message: lower bound.
		{topic: "fink_sso_ztf_candidates_ztf", count: 10, truncated: true},
	})
}

// The run of the current night has no end bound yet: no message carries a
// timestamp past it, so the count runs up to the high watermark.
func TestComputeDeltasWithoutEndBound(t *testing.T) {
	hwm := map[string]int64{"fink_early_sn_candidates_ztf:0": 5000}
	earliest := map[string]int64{"fink_early_sn_candidates_ztf:0": 0}
	start := map[string]int64{"fink_early_sn_candidates_ztf:0": 4200}
	end := map[string]int64{"fink_early_sn_candidates_ztf:0": unknownCount}

	counts := computeDeltas(hwm, earliest, start, end)

	assert.Equal(t, counts, []topicCount{
		{topic: "fink_early_sn_candidates_ztf", count: 800, truncated: false},
	})
}

func TestComputeDeltasSumsPartitions(t *testing.T) {
	hwm := map[string]int64{"fink_early_sn_candidates_ztf:0": 5000, "fink_early_sn_candidates_ztf:1": 3000}
	earliest := map[string]int64{"fink_early_sn_candidates_ztf:0": 0, "fink_early_sn_candidates_ztf:1": 0}
	start := map[string]int64{"fink_early_sn_candidates_ztf:0": 1000, "fink_early_sn_candidates_ztf:1": 500}
	end := map[string]int64{"fink_early_sn_candidates_ztf:0": 1750, "fink_early_sn_candidates_ztf:1": 900}

	counts := computeDeltas(hwm, earliest, start, end)

	assert.Equal(t, counts, []topicCount{
		{topic: "fink_early_sn_candidates_ztf", count: 1150, truncated: false},
	})
}

// A topic created after the window: every message it holds was produced later,
// so both bounds land on the same offset.
func TestComputeDeltasIgnoresLaterTopic(t *testing.T) {
	hwm := map[string]int64{"fink_new_filter_ztf:0": 40}
	earliest := map[string]int64{"fink_new_filter_ztf:0": 0}
	start := map[string]int64{"fink_new_filter_ztf:0": 0}
	end := map[string]int64{"fink_new_filter_ztf:0": 0}

	counts := computeDeltas(hwm, earliest, start, end)

	assert.Equal(t, counts, []topicCount{
		{topic: "fink_new_filter_ztf", count: 0, truncated: false},
	})
}

func TestRunWindow(t *testing.T) {
	for _, tc := range []struct {
		start, stop string
		from, to    time.Duration
	}{
		{"00:01", "20:00", time.Minute, 20 * time.Hour},
		{"33:00", "47:00", 33 * time.Hour, 47 * time.Hour},
		{"12:30", "24:15", 12*time.Hour + 30*time.Minute, 24*time.Hour + 15*time.Minute},
		{"36:00", "60:00", 36 * time.Hour, 60 * time.Hour},
	} {
		window, err := parseRunWindow(tc.start, tc.stop)
		if err != nil {
			t.Fatal(err)
		}
		start, stop, err := window.bounds("20261231")
		if err != nil {
			t.Fatal(err)
		}
		night := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
		assert.Equal(t, start, night.Add(tc.from))
		assert.Equal(t, stop, night.Add(tc.to))
	}
}

func TestRunWindowInvalid(t *testing.T) {
	for _, tc := range [][2]string{
		{"-1:00", "20:00"}, {"12:60", "20:00"}, {"00:00", "24:0"},
		{"12:00", "12:00"}, {"20:00", "10:00"}, {"00:00", "999999999999:00"},
	} {
		if _, err := parseRunWindow(tc[0], tc[1]); err == nil {
			t.Errorf("expected invalid window for %q to %q", tc[0], tc[1])
		}
	}
	if _, _, err := (runWindow{}).bounds("2026-08-10"); err == nil {
		t.Error("expected an error on a night that is not YYYYMMDD")
	}
}

func TestSurveyCounts(t *testing.T) {
	stop := time.Date(2026, 10, 7, 20, 0, 0, 0, time.UTC)
	survey := &fakeKafka{
		topicList: []string{"ztf_20261007_a", "ztf_20261007_b", "other_ztf_20261007", "ztf_20261008"},
		latest: map[string]int64{
			"ztf_20261007_a:0": 20, "ztf_20261007_a:1": 11, "ztf_20261007_a:2": 0,
			"ztf_20261007_b:0": 4, "other_ztf_20261007:0": 7, "ztf_20261008:0": 8,
		},
		byTime: map[int64]map[string]int64{
			stop.UnixMilli(): {"ztf_20261007_a:0": 17, "ztf_20261007_a:1": unknownCount},
		},
	}
	r := &balanceReporter{survey: survey, surveyTopic: "ztf_{night}.*"}
	total, late, err := r.surveyCounts("20261007", stop)
	assert.Equal(t, err, nil)
	assert.Equal(t, total, int64(35))
	assert.Equal(t, late, int64(3))

	total, late, err = r.surveyCounts("20260901", stop)
	assert.Equal(t, err, nil)
	assert.Equal(t, total, unknownCount)
	assert.Equal(t, late, unknownCount)
	assert.Equal(t, survey.calls, 2)

	survey.latest["ztf_20261007_a:0"] = unknownCount
	total, late, err = r.surveyCounts("20261007", stop)
	assert.Equal(t, err, nil)
	assert.Equal(t, total, unknownCount)
	assert.Equal(t, late, unknownCount)

	survey.err = errors.New("survey unavailable")
	if _, _, err := r.surveyCounts("20261007", stop); err == nil {
		t.Error("expected a survey broker error")
	}
}

func TestSurveyCountsAtStop(t *testing.T) {
	stop := time.UnixMilli(1_700_000_000_000).UTC()
	addr := newFakeCluster(t, kfake.SeedTopics(2, "ztf_20231114_programid1"))
	produce(t, addr, "ztf_20231114_programid1", []time.Time{stop.Add(-time.Second), stop, stop.Add(time.Second)})
	r := &balanceReporter{survey: plaintextClient(t, addr), surveyTopic: "ztf_{night}_programid1"}
	total, late, err := r.surveyCounts("20231114", stop)
	assert.Equal(t, err, nil)
	assert.Equal(t, total, int64(3))
	assert.Equal(t, late, int64(2))
}

func TestSurveyBalanceUsesSeparateClusters(t *testing.T) {
	window, err := parseRunWindow("33:00", "47:00")
	if err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 10, 8, 9, 0, 0, 0, time.UTC)
	stop := start.Add(14 * time.Hour)
	survey := newFakeCluster(t, kfake.SeedTopics(1, "ztf_20261007_a"))
	broker := newFakeCluster(t, kfake.SeedTopics(1, "fink_a_ztf"))
	produce(t, survey, "ztf_20261007_a", []time.Time{start, stop, stop.Add(time.Minute)})
	produce(t, broker, "fink_a_ztf", []time.Time{start.Add(-time.Minute), start, stop})
	r := &balanceReporter{
		window: window, hdfs: &fakeHdfs{},
		kafka: plaintextClient(t, broker), topicPrefix: "fink_",
		survey: plaintextClient(t, survey), surveyTopic: "ztf_{night}.*",
	}
	got, err := r.balance("20261007")
	if err != nil {
		t.Fatal(err)
	}
	assert.Equal(t, got.survey, int64(3))
	assert.Equal(t, got.late, int64(2))
	assert.Equal(t, got.perTopic, []topicCount{{topic: "fink_a_ztf", count: 1}})
}

func TestSurveyReport(t *testing.T) {
	var out strings.Builder
	printReport(&out, []nightBalance{
		{night: "20261006", survey: unknownCount, late: unknownCount},
		{night: "20261007", survey: 35, consumed: 32, late: 3},
	}, "/user/185", false)
	lines := strings.Split(out.String(), "\n")
	assert.Equal(t, strings.Fields(lines[2])[:4], []string{"NIGHT", "SURVEY", "IN(kafka)", "LATE"})
	assert.Equal(t, strings.Fields(lines[3])[:4], []string{"20261006", "-", "0", "-"})
	assert.Equal(t, strings.Fields(lines[4])[:4], []string{"20261007", "35", "32", "3"})
}

func TestFormatBytes(t *testing.T) {
	assert.Equal(t, formatBytes(unknownCount), "n/a")
	assert.Equal(t, formatBytes(512), "512B")
	assert.Equal(t, formatBytes(4823456789), "4.5GiB")
}

// fakeHdfs is an in-memory hdfsReader: dirs maps a directory to its entries,
// files a file to its content, sizes a dataset to its file count and size.
type fakeHdfs struct {
	dirs  map[string][]string
	files map[string]string
	sizes map[string][2]int64
}

func (f *fakeHdfs) list(dir string) ([]string, error) {
	if entries, ok := f.dirs[dir]; ok {
		return entries, nil
	}
	return nil, os.ErrNotExist
}

func (f *fakeHdfs) count(dataPath string) (int64, int64, error) {
	if size, ok := f.sizes[dataPath]; ok {
		return size[0], size[1], nil
	}
	return unknownCount, unknownCount, os.ErrNotExist
}

func (f *fakeHdfs) cat(filePath string) (string, error) {
	if content, ok := f.files[filePath]; ok {
		return content, nil
	}
	return "", os.ErrNotExist
}

func (f *fakeHdfs) close() {}

func TestNightsKeepsOnlyNightDirectories(t *testing.T) {
	reporter := &balanceReporter{prefix: "/user/185", hdfs: &fakeHdfs{dirs: map[string][]string{
		"/user/185/raw": {"20260811", "_spark_metadata", "20260809", "2026081"},
	}}}

	nights, err := reporter.nights()
	if err != nil {
		t.Fatalf("unexpected error: %s", err)
	}
	assert.Equal(t, nights, []string{"20260809", "20260811"})
}

// Before the first run, <prefix>/raw does not exist yet: that is an empty
// report, not an error, or the daily CronJob fails on every fresh deployment.
func TestNightsWithoutRawDataset(t *testing.T) {
	reporter := &balanceReporter{prefix: "/user/185", hdfs: &fakeHdfs{}}

	nights, err := reporter.nights()
	if err != nil {
		t.Fatalf("unexpected error: %s", err)
	}
	assert.Equal(t, nights, []string{})
}

// Any other failure to list <prefix>/raw (denied exec, unreachable NameNode)
// must still fail the report.
func TestNightsFailsWhenRawCannotBeListed(t *testing.T) {
	reporter := &balanceReporter{prefix: "/user/185", hdfs: &failingHdfs{}}

	if _, err := reporter.nights(); err == nil {
		t.Error("expected an error when <prefix>/raw cannot be listed")
	}
}

// failingHdfs fails every read, like an HDFS that cannot be reached.
type failingHdfs struct{ fakeHdfs }

func (f *failingHdfs) list(dir string) ([]string, error) {
	return nil, errors.New("connection refused")
}

// Only a committed batch counts: offsets/2 is planned but not committed.
func TestConsumedReadsLastCommittedBatch(t *testing.T) {
	checkpoint := "/user/185/raw_checkpoint/20260810"
	reporter := &balanceReporter{prefix: "/user/185", hdfs: &fakeHdfs{
		dirs: map[string][]string{checkpoint + "/commits": {"0", "1"}},
		files: map[string]string{
			checkpoint + "/offsets/1": checkpointBatch,
			checkpoint + "/offsets/2": strings.Replace(checkpointBatch, "1841233", "9999999", 1),
		},
	}}

	assert.Equal(t, reporter.consumed("20260810"), int64(3681135))
}

// A missing checkpoint, a run that committed nothing and an unreadable batch
// must all read as unknown, not as zero alert.
func TestConsumedUnknown(t *testing.T) {
	checkpoint := "/user/185/raw_checkpoint/20260810"

	for name, fake := range map[string]*fakeHdfs{
		"no checkpoint":  {},
		"no commit":      {dirs: map[string][]string{checkpoint + "/commits": {}}},
		"missing offset": {dirs: map[string][]string{checkpoint + "/commits": {"3"}}},
	} {
		reporter := &balanceReporter{prefix: "/user/185", hdfs: fake}
		if got := reporter.consumed("20260810"); got != unknownCount {
			t.Errorf("%s: consumed = %d, want unknown", name, got)
		}
	}
}

func TestDataset(t *testing.T) {
	reporter := &balanceReporter{prefix: "/user/185", hdfs: &fakeHdfs{sizes: map[string][2]int64{
		"/user/185/raw/20260810": {42, 4823456789},
	}}}

	files, bytes := reporter.dataset("/user/185/raw/20260810")
	assert.Equal(t, files, int64(42))
	assert.Equal(t, bytes, int64(4823456789))

	files, bytes = reporter.dataset("/user/185/science/20260810")
	assert.Equal(t, files, unknownCount)
	assert.Equal(t, bytes, unknownCount)
}

// An unreachable NameNode must fail fast with an error, not hang the report.
func TestNativeReaderUnreachableNamenode(t *testing.T) {
	start := time.Now()
	// TEST-NET-1 (RFC 5737): never routed, so the dial runs into its timeout
	// or is refused at once, depending on the host network.
	if _, err := newNativeReader([]string{"192.0.2.1:8020"}, "185"); err == nil {
		t.Fatal("expected an error on an unreachable NameNode")
	}
	if elapsed := time.Since(start); elapsed > hdfsDialTimeout+5*time.Second {
		t.Errorf("connection attempt took %s, beyond the dial timeout", elapsed)
	}
}

// fakeKafka is an in-memory kafkaClient. The offsets are keyed by
// "topic:partition" and only those of the requested topics are returned.
type fakeKafka struct {
	topicList []string
	err       error
	latest    map[string]int64
	earliest  map[string]int64
	byTime    map[int64]map[string]int64
	calls     int
}

func (f *fakeKafka) topics(ctx context.Context) ([]string, error) {
	return f.topicList, f.err
}

func (f *fakeKafka) offsets(ctx context.Context, topics []string, spec offsetSpec) (map[string]int64, error) {
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	source := f.byTime[spec.afterMilli]
	if spec.latest {
		source = f.latest
	} else if spec.earliest {
		source = f.earliest
	}
	res := map[string]int64{}
	for key, offset := range source {
		for _, topic := range topics {
			if strings.HasPrefix(key, topic+":") {
				res[key] = offset
			}
		}
	}
	return res, nil
}

func (f *fakeKafka) close() {}

// Before the broker distributes its first alert, no filter topic exists: the
// report must be empty, not fail, so that it succeeds and is simply retried
// later. No offsets are requested then.
func TestFilterCountsWithoutFilterTopic(t *testing.T) {
	kafka := &fakeKafka{topicList: []string{"sim_ztf_public_20261130"}}
	reporter := &balanceReporter{kafka: kafka, topicPrefix: "fink_"}

	counts, err := reporter.filterCounts(time.Now().Add(-time.Hour), time.Now())

	assert.Equal(t, err, nil)
	assert.Equal(t, len(counts), 0)
	assert.Equal(t, kafka.calls, 0)
}

// Any failure to read Kafka (unreachable broker, bad credentials) still fails
// the report.
func TestFilterCountsFailsOnOtherErrors(t *testing.T) {
	reporter := &balanceReporter{kafka: &fakeKafka{err: errors.New("broker down")}, topicPrefix: "fink_"}

	_, err := reporter.filterCounts(time.Now().Add(-time.Hour), time.Now())

	assert.Equal(t, err != nil, true)
}

var (
	testWindowStart = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	testWindowEnd   = testWindowStart.Add(24 * time.Hour)
)

func windowKafka(topics []string, hwm, earliest, start, end map[string]int64) *fakeKafka {
	return &fakeKafka{
		topicList: topics,
		latest:    hwm,
		earliest:  earliest,
		byTime: map[int64]map[string]int64{
			testWindowStart.UnixMilli(): start,
			testWindowEnd.UnixMilli():   end,
		},
	}
}

func TestFilterCounts(t *testing.T) {
	kafka := windowKafka([]string{"fink_a_ztf"},
		map[string]int64{"fink_a_ztf:0": 5000},
		map[string]int64{"fink_a_ztf:0": 0},
		map[string]int64{"fink_a_ztf:0": 1000},
		map[string]int64{"fink_a_ztf:0": 1750})
	reporter := &balanceReporter{kafka: kafka, topicPrefix: "fink_"}

	counts, err := reporter.filterCounts(testWindowStart, testWindowEnd)

	assert.Equal(t, err, nil)
	assert.Equal(t, counts, []topicCount{{topic: "fink_a_ztf", count: 750}})
}

func TestFilterCountsIgnoresOtherPrefix(t *testing.T) {
	kafka := windowKafka([]string{"fink_a_ztf", "k8s_fink_a_ztf"},
		map[string]int64{"fink_a_ztf:0": 9000, "k8s_fink_a_ztf:0": 500},
		map[string]int64{"fink_a_ztf:0": 0, "k8s_fink_a_ztf:0": 0},
		map[string]int64{"fink_a_ztf:0": 100, "k8s_fink_a_ztf:0": 100},
		map[string]int64{"fink_a_ztf:0": 8000, "k8s_fink_a_ztf:0": 300})
	reporter := &balanceReporter{kafka: kafka, topicPrefix: "k8s_fink_"}

	counts, err := reporter.filterCounts(testWindowStart, testWindowEnd)

	assert.Equal(t, err, nil)
	assert.Equal(t, counts, []topicCount{{topic: "k8s_fink_a_ztf", count: 200}})
}

// The run of the current night has no end bound: the count goes up to the high
// watermark.
func TestFilterCountsTimestampPastLastRecord(t *testing.T) {
	kafka := windowKafka([]string{"fink_a_ztf"},
		map[string]int64{"fink_a_ztf:0": 10},
		map[string]int64{"fink_a_ztf:0": 0},
		map[string]int64{"fink_a_ztf:0": 4},
		map[string]int64{"fink_a_ztf:0": unknownCount})
	reporter := &balanceReporter{kafka: kafka, topicPrefix: "fink_"}

	counts, err := reporter.filterCounts(testWindowStart, testWindowEnd)

	assert.Equal(t, err, nil)
	assert.Equal(t, counts, []topicCount{{topic: "fink_a_ztf", count: 6}})
}

// A partition the broker did not answer for in the window lookups counts as
// zero, without panic.
func TestFilterCountsPartitionMissingFromAnswer(t *testing.T) {
	kafka := windowKafka([]string{"fink_a_ztf"},
		map[string]int64{"fink_a_ztf:0": 10},
		map[string]int64{},
		map[string]int64{},
		map[string]int64{})
	reporter := &balanceReporter{kafka: kafka, topicPrefix: "fink_"}

	counts, err := reporter.filterCounts(testWindowStart, testWindowEnd)

	assert.Equal(t, err, nil)
	assert.Equal(t, counts, []topicCount{{topic: "fink_a_ztf", count: 0}})
}

func TestDistributed(t *testing.T) {
	kafka := &fakeKafka{
		topicList: []string{"fink_ztf_20261130"},
		latest:    map[string]int64{"fink_ztf_20261130:0": 40, "fink_ztf_20261130:1": 2},
	}
	reporter := &balanceReporter{kafka: kafka, topicPrefix: "fink_"}

	assert.Equal(t, reporter.distributed("20261130"), int64(42))
}

func TestDistributedUsesPrefix(t *testing.T) {
	kafka := &fakeKafka{
		topicList: []string{"fink_ztf_20261130", "k8s_fink_ztf_20261130"},
		latest:    map[string]int64{"k8s_fink_ztf_20261130:0": 7, "fink_ztf_20261130:0": 99},
	}
	reporter := &balanceReporter{kafka: kafka, topicPrefix: "k8s_fink_"}

	assert.Equal(t, reporter.distributed("20261130"), int64(7))
}

// A partition whose offset could not be read makes the sum a lower bound, not
// the count: report it as unknown rather than a low number.
func TestDistributedPartialPartitionIsUnknown(t *testing.T) {
	kafka := &fakeKafka{
		topicList: []string{"fink_ztf_20261130"},
		latest:    map[string]int64{"fink_ztf_20261130:0": 5, "fink_ztf_20261130:1": unknownCount},
	}
	reporter := &balanceReporter{kafka: kafka, topicPrefix: "fink_"}

	assert.Equal(t, reporter.distributed("20261130"), unknownCount)
}

// An existing counting topic that received nothing counts 0, not unknown.
func TestDistributedEmptyTopicIsZero(t *testing.T) {
	kafka := &fakeKafka{
		topicList: []string{"fink_ztf_20261130"},
		latest:    map[string]int64{"fink_ztf_20261130:0": 0, "fink_ztf_20261130:1": 0},
	}
	reporter := &balanceReporter{kafka: kafka, topicPrefix: "fink_"}

	assert.Equal(t, reporter.distributed("20261130"), int64(0))
}

func TestDistributedMissingCountingTopic(t *testing.T) {
	kafka := &fakeKafka{topicList: []string{"fink_ztf_20261129"}}
	reporter := &balanceReporter{kafka: kafka, topicPrefix: "fink_"}

	assert.Equal(t, reporter.distributed("20261130"), unknownCount)
	assert.Equal(t, kafka.calls, 0)
}

func TestDistributedOnKafkaError(t *testing.T) {
	reporter := &balanceReporter{kafka: &fakeKafka{err: errors.New("down")}, topicPrefix: "fink_"}

	assert.Equal(t, reporter.distributed("20261130"), unknownCount)
}

// The counting topic is created on first use: the pseudo-partition -1 a broker
// answers for a topic it does not hold is no data.
func TestDistributedIgnoresPseudoPartition(t *testing.T) {
	kafka := &fakeKafka{
		topicList: []string{"fink_ztf_20261130"},
		latest:    map[string]int64{"fink_ztf_20261130:-1": unknownCount},
	}
	reporter := &balanceReporter{kafka: kafka, topicPrefix: "fink_"}

	assert.Equal(t, reporter.distributed("20261130"), unknownCount)
}

// A real client against a fake cluster: only the filter topics of the prefix
// are counted, within the window, and the counting topic is read per night.
func TestBalanceKafkaCountsOnKfake(t *testing.T) {
	addr := newFakeCluster(t, kfake.SeedTopics(1, "fink_early_sn_ztf", "k8s_fink_early_sn_ztf", "fink_ztf_20261130"))
	inside := testWindowStart.Add(time.Hour)
	before := testWindowStart.Add(-time.Hour)
	produce(t, addr, "fink_early_sn_ztf", []time.Time{before, inside, inside, inside})
	produce(t, addr, "k8s_fink_early_sn_ztf", []time.Time{inside, inside, inside, inside, inside})
	produce(t, addr, "fink_ztf_20261130", []time.Time{inside, inside, inside, inside, inside, inside})

	reporter := &balanceReporter{kafka: plaintextClient(t, addr), topicPrefix: "fink_"}

	counts, err := reporter.filterCounts(testWindowStart, testWindowEnd)

	assert.Equal(t, err, nil)
	assert.Equal(t, len(counts), 1)
	assert.Equal(t, counts[0].topic, "fink_early_sn_ztf")
	assert.Equal(t, counts[0].count, int64(3))
	assert.Equal(t, reporter.distributed("20261130"), int64(6))
}

// A fake Fink API answering the statistics of one night, as the production
// one does: a list of one row, the basic counts as strings, some class counts
// as numbers.
func newFakeProdAPI(t *testing.T, status int, body string, delay time.Duration) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/statistics" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		var query map[string]string
		if err := json.NewDecoder(r.Body).Decode(&query); err != nil || query["date"] != "20261018" {
			t.Errorf("unexpected query %v (%v)", query, err)
		}
		time.Sleep(delay)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	return server
}

func TestFetchProdStats(t *testing.T) {
	server := newFakeProdAPI(t, http.StatusOK,
		`[{"basic:raw":"207188","basic:sci":"117935","class:ClG":3,"key:key":"ztf_20261018"}]`, 0)

	stats, err := fetchProdStats(server.Client(), server.URL, "20261018")
	if err != nil {
		t.Fatalf("unexpected error: %s", err)
	}
	assert.Equal(t, stats, prodStats{raw: 207188, sci: 117935})
}

// The API answers an empty list for a night it does not know (yet).
func TestFetchProdStatsUnknownNight(t *testing.T) {
	server := newFakeProdAPI(t, http.StatusOK, `[]`, 0)

	if _, err := fetchProdStats(server.Client(), server.URL, "20261018"); err == nil {
		t.Fatal("expected an error for a night missing from the statistics")
	}
}

func TestFetchProdStatsServerError(t *testing.T) {
	server := newFakeProdAPI(t, http.StatusInternalServerError, `oops`, 0)

	if _, err := fetchProdStats(server.Client(), server.URL, "20261018"); err == nil {
		t.Fatal("expected an error on HTTP 500")
	}
}

// A server that accepts the request but does not answer must not hang the
// report.
func TestFetchProdStatsTimeout(t *testing.T) {
	server := newFakeProdAPI(t, http.StatusOK, `[]`, time.Second)
	client := server.Client()
	client.Timeout = 100 * time.Millisecond

	start := time.Now()
	if _, err := fetchProdStats(client, server.URL, "20261018"); err == nil {
		t.Fatal("expected an error on a timeout")
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Errorf("request took %s, beyond the client timeout", elapsed)
	}
}

func TestFormatCheck(t *testing.T) {
	prod := &prodStats{raw: 207188, sci: 117935}
	cases := []struct {
		name        string
		consumed    int64
		distributed int64
		prod        *prodStats
		want        string
	}{
		{"both equal", 207188, 117935, prod, "OK"},
		{"science missing", 207188, 51643, prod, "sci -66292"},
		{"both differ", 207190, 117936, prod, "raw +2 sci +1"},
		{"distribution unknown", 207188, unknownCount, prod, "sci n/a"},
		{"no production statistics", 207188, 117935, nil, "n/a"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, formatCheck(c.consumed, c.distributed, c.prod), c.want)
		})
	}
}

func reportBalances() []nightBalance {
	return []nightBalance{
		{night: "20261016", consumed: 195927, distributed: 105484,
			prod: &prodStats{raw: 195927, sci: 105484}},
		{night: "20261018", consumed: 207188, distributed: 51643,
			prod: &prodStats{raw: 207188, sci: 117935}},
		{night: "20261021", consumed: 1000, distributed: 500},
	}
}

func TestPrintReportWithoutProd(t *testing.T) {
	var out strings.Builder
	printReport(&out, reportBalances(), "/user/185", false)

	if strings.Contains(out.String(), "PROD") || strings.Contains(out.String(), "CHECK") {
		t.Errorf("unexpected production columns:\n%s", out.String())
	}
}

func TestPrintReportWithProd(t *testing.T) {
	var out strings.Builder
	printReport(&out, reportBalances(), "/user/185", true)

	// Rows of the balance table only: the per-topic section below it starts
	// with the nights too.
	lines := map[string][]string{}
	for _, line := range strings.Split(out.String(), "\n") {
		fields := strings.Fields(line)
		if len(fields) > 0 && fields[0] == "TOTAL" {
			break
		}
		if len(fields) > 0 {
			lines[fields[0]] = fields
		}
	}
	assert.Equal(t, lines["NIGHT"][len(lines["NIGHT"])-3:], []string{"PROD(raw)", "PROD(sci)", "CHECK"})
	assert.Equal(t, lines["20261016"][len(lines["20261016"])-3:], []string{"195927", "105484", "OK"})
	assert.Equal(t, lines["20261018"][len(lines["20261018"])-4:], []string{"207188", "117935", "sci", "-66292"})
	assert.Equal(t, lines["20261021"][len(lines["20261021"])-3:], []string{"n/a", "n/a", "n/a"})
}

// One night known to the production, one it does not know: the report keeps
// going, the second night stays without production statistics.
func TestAddProdStats(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var query map[string]string
		_ = json.NewDecoder(r.Body).Decode(&query)
		if query["date"] == "20261018" {
			_, _ = w.Write([]byte(`[{"basic:raw":"207188","basic:sci":"117935"}]`))
			return
		}
		_, _ = w.Write([]byte(`[]`))
	}))
	defer server.Close()

	balances := []nightBalance{{night: "20261018"}, {night: "20261021"}}
	addProdStats(balances, server.Client(), server.URL)

	assert.Equal(t, balances[0].prod, &prodStats{raw: 207188, sci: 117935})
	if balances[1].prod != nil {
		t.Errorf("expected no production statistics for 20261021, got %v", balances[1].prod)
	}
}

func TestBalanceVerdict(t *testing.T) {
	cases := []struct {
		consumed, distributed int64
		want                  string
	}{
		{1234, 567, "BALANCE: ok consumed=1234 distributed=567"},
		{0, 0, "BALANCE: empty consumed=0 distributed=0"},
		{10, 0, "BALANCE: empty consumed=10 distributed=0"},
		{0, 10, "BALANCE: empty consumed=0 distributed=10"},
	}
	for _, c := range cases {
		assert.Equal(t, balanceVerdict(c.consumed, c.distributed), c.want)
	}
}

// The verdict line follows the TOTAL row, before the per-topic section, and
// sums the same counts: 195927+207188+1000 and 105484+51643+500. A night with
// an unknown count is left out, as in TOTAL.
func TestPrintReportVerdict(t *testing.T) {
	balances := append(reportBalances(),
		nightBalance{night: "20261022", consumed: unknownCount, distributed: unknownCount})
	var out strings.Builder
	printReport(&out, balances, "/user/185", false)

	lines := strings.Split(out.String(), "\n")
	total, verdict, perTopic := -1, -1, -1
	for i, line := range lines {
		switch {
		case strings.HasPrefix(strings.TrimSpace(line), "TOTAL"):
			total = i
		case line == "BALANCE: ok consumed=404115 distributed=157627":
			verdict = i
		case strings.HasPrefix(line, "Distribution per filter topic"):
			perTopic = i
		}
	}
	if total < 0 || verdict < total || perTopic < verdict {
		t.Errorf("verdict line missing or misplaced (TOTAL %d, BALANCE %d, per topic %d):\n%s",
			total, verdict, perTopic, out.String())
	}
}

func TestPrintNoNightVerdict(t *testing.T) {
	var out strings.Builder
	printNoNight(&out, "/user/185")
	if !strings.Contains(out.String(), "No observing night under /user/185/raw yet\n") {
		t.Errorf("missing no-night message:\n%s", out.String())
	}
	if !strings.HasSuffix(out.String(), "BALANCE: empty consumed=0 distributed=0\n") {
		t.Errorf("missing empty verdict:\n%s", out.String())
	}
}

func TestGetFinkTopicsUsesPrefix(t *testing.T) {
	kafka := &fakeKafka{topicList: []string{"fink_a_ztf", "k8s_fink_a_ztf", "sim_ztf_public_20261130"}}
	got, err := getFinkTopics(context.Background(), kafka, "k8s_fink_")
	if err != nil {
		t.Fatal(err)
	}
	assert.Equal(t, got, []string{"k8s_fink_a_ztf"})
}
