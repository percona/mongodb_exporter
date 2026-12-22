// mongodb_exporter
// Copyright (C) 2017 Percona LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package exporter

import (
	"testing"
	"time"

	"github.com/AlekSi/pointer"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
)

type staticCollector []prometheus.Metric

func (c staticCollector) Describe(ch chan<- *prometheus.Desc) {
	for _, metric := range c {
		ch <- metric.Desc()
	}
}

func (c staticCollector) Collect(ch chan<- prometheus.Metric) {
	for _, metric := range c {
		ch <- metric
	}
}

// Test metric renaming and labeling.
func TestMetricName(t *testing.T) {
	tcs := []struct {
		prefix     string
		name       string
		wantMetric string
		wantLabel  string
	}{
		{
			prefix:     "serverStatus.metrics.commands.saslStart.",
			name:       "total",
			wantMetric: "mongodb_ss_metrics_commands_saslStart_total",
		},
		{
			prefix:     "serverStatus.metrics.commands._configsvrShardCollection.",
			name:       "failed",
			wantMetric: "mongodb_ss_metrics_commands_configsvrShardCollection_failed",
		},
		{
			prefix:     "serverStatus.wiredTiger.lock.",
			name:       "metadata lock acquisitions",
			wantMetric: "mongodb_ss_wt_lock_metadata_lock_acquisitions",
		},
		{
			prefix:     "serverStatus.wiredTiger.perf.",
			name:       "file system write latency histogram (bucket 5) - 500-999ms",
			wantMetric: "mongodb_ss_wt_perf",
			wantLabel:  "perf_bucket",
		},
		{
			prefix:     "serverStatus.wiredTiger.transaction.",
			name:       "rollback to stable updates removed from lookaside",
			wantMetric: "mongodb_ss_wt_txn_rollback_to_stable_updates_removed_from_lookaside",
		},
	}

	for _, tc := range tcs {
		metric, label := nameAndLabel(tc.prefix, tc.name)
		assert.Equal(t, tc.wantMetric, metric, tc.prefix+tc.name)
		assert.Equal(t, tc.wantLabel, label, tc.prefix+tc.name)
	}
}

func TestPrometeusize(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{
			in:   "serverStatus.wiredTiger.transaction.transaction checkpoint most recent time (msecs)",
			want: "mongodb_ss_wt_txn_transaction_checkpoint_most_recent_time_msecs",
		},
		{
			in:   "serverStatus.wiredTiger.thread-yield.page acquire time sleeping (usecs)",
			want: "mongodb_ss_wt_thread_yield_page_acquire_time_sleeping_usecs",
		},
		{
			in:   "serverStatus.opLatencies.reads.latency",
			want: "mongodb_ss_opLatencies_reads_latency",
		},
		{
			in:   "replSetGetStatus.optimes.lastCommittedOpTime.t",
			want: "mongodb_rs_optimes_lastCommittedOpTime_t",
		},
		{
			in:   "systemMetrics.memory.Active_kb",
			want: "mongodb_sys_memory_Active_kb",
		},
		{
			in:   "local.oplog.rs.stats.wiredTiger.block-manager.checkpoint size",
			want: "mongodb_oplog_stats_wt_block_manager_checkpoint_size",
		},
		{
			in:   "local.oplog.rs.stats.storageSize",
			want: "mongodb_oplog_stats_storageSize",
		},
		{
			in:   "collstats_storage.wiredTiger.xxx",
			want: "mongodb_collstats_storage_wt_xxx",
		},

		{
			in:   "collstats_storage.indexDetails.xxx",
			want: "mongodb_collstats_storage_idx_xxx",
		},
		{
			in:   "collStats.storageStats.xxx",
			want: "mongodb_collstats_storage_xxx",
		},
		{
			in:   "collStats.latencyStats.xxx",
			want: "mongodb_collstats_latency_xxx",
		},
	}

	for _, test := range tests {
		got := prometheusize(test.in)
		assert.Equal(t, test.want, got)
	}
}

// Test supported value types conversion.
func TestMakeRawMetric(t *testing.T) {
	prefix := "serverStatus.transactions."
	name := "retriedCommandsCount"
	testCases := []struct {
		value   any
		wantVal *float64
	}{
		{value: true, wantVal: pointer.ToFloat64(1)},
		{value: false, wantVal: pointer.ToFloat64(0)},
		{value: int32(1), wantVal: pointer.ToFloat64(1)},
		{value: int64(2), wantVal: pointer.ToFloat64(2)},
		{value: float32(1.23), wantVal: new(float64(float32(1.23)))},
		{value: float64(1.23), wantVal: new(1.23)},
		{value: primitive.A{}, wantVal: nil},
		{value: primitive.Timestamp{T: 123, I: 456}, wantVal: pointer.ToFloat64(123)},
		{value: "zapp", wantVal: nil},
		{value: []byte{}, wantVal: nil},
		{value: time.Date(2020, 6, 15, 0, 0, 0, 0, time.UTC), wantVal: nil},
	}

	ln := make([]string, 0) // needs pre-allocation to accomplish pre-allocation for labels
	lv := make([]string, 0)

	fqName := prometheusize(prefix + name)
	help := metricHelp(prefix, name)

	for _, tc := range testCases {
		var want *rawMetric
		if tc.wantVal != nil {
			want = &rawMetric{
				fqName: fqName,
				help:   help,
				ln:     ln,
				lv:     lv,
				val:    *tc.wantVal,
				vt:     prometheus.CounterValue,
			}
		}

		m, err := makeRawMetric(prefix, name, tc.value, nil)

		assert.NoError(t, err)
		assert.Equal(t, want, m)
	}
}

func TestRawToCompatibleRawMetric(t *testing.T) {
	testCases := []struct {
		in   *rawMetric
		want *rawMetric
	}{
		{
			in: &rawMetric{
				fqName: "mongodb_ss_opLatencies_commands_latency",
				val:    float64(1),
				vt:     prometheus.UntypedValue,
			},
			want: &rawMetric{
				fqName: "mongodb_ss_opLatencies_latency",
				help:   "mongodb_ss_opLatencies_latency",
				ln:     []string{"op_type"},
				lv:     []string{"commands"},
				val:    1,
				vt:     3,
			},
		},
		{
			in: &rawMetric{
				fqName: "mongodb_ss_opLatencies_commands_ops",
				val:    float64(1),
				vt:     prometheus.UntypedValue,
			},
			want: &rawMetric{
				fqName: "mongodb_ss_opLatencies_ops",
				help:   "mongodb_ss_opLatencies_ops",
				ln:     []string{"op_type"},
				lv:     []string{"commands"},
				val:    1,
				vt:     3,
			},
		},
	}

	for _, tc := range testCases {
		m := metricRenameAndLabel(tc.in, specialConversions)
		assert.Equal(t, m[0], tc.want)
	}
}

// Histogram buckets must not trigger "was collected before with the same name and label values".
func TestHistogramMetricsDoNotCollide(t *testing.T) {
	t.Parallel()

	metrics := makeMetricsWithHistograms("serverStatus.metrics.query.multiPlanner.histograms", bson.M{
		"sbeMicros": primitive.A{
			bson.M{"lowerBound": int64(0), "count": int64(3)},
			bson.M{"lowerBound": int64(1024), "count": int64(7)},
		},
	}, nil, true, true)

	metricsByName := gatherMetrics(t, metrics)

	assert.NotContains(t, metricsByName, "mongodb_ss_metrics_query_multiPlanner_histograms_sbeMicros_lowerBound")

	bucketCounts, ok := metricsByName["mongodb_ss_metrics_query_multiPlanner_histograms_sbeMicros_count"]
	require.True(t, ok)
	assert.Len(t, bucketCounts.GetMetric(), 2)

	assert.Equal(t, map[string]float64{
		"0":    3,
		"1024": 7,
	}, valuesByLabel(bucketCounts, histogramBoundLabel))
}

func TestHistogramMetricsAreSkippedByDefault(t *testing.T) {
	t.Parallel()

	metrics := makeMetrics("serverStatus.metrics.query.multiPlanner", bson.M{
		"histograms": bson.M{
			"sbeMicros": primitive.A{
				bson.M{"lowerBound": int64(0), "count": int64(3)},
				bson.M{"lowerBound": int64(1024), "count": int64(7)},
			},
		},
	}, nil, true)

	assert.Empty(t, metrics)

	metrics = makeMetrics("serverStatus.metrics.query.multiPlanner.histograms", bson.M{
		"sbeMicros": primitive.A{
			bson.M{"lowerBound": int64(0), "count": int64(3)},
			bson.M{"lowerBound": int64(1024), "count": int64(7)},
		},
	}, nil, true)

	assert.Empty(t, metrics)
}

// Buckets are recognized by their shape, so a histogram under a name the exporter does not know
// neither collides when histograms are enabled nor is collected when they are not.
func TestHistogramBucketsUnderAnyName(t *testing.T) {
	t.Parallel()

	m := bson.M{
		"waitTimeMicros": primitive.A{
			bson.M{"lowerBound": int64(0), "count": int64(5)},
			bson.M{"lowerBound": int64(100), "count": int64(9)},
		},
		"processing": int64(1),
	}

	metricsByName := gatherMetrics(t, makeMetricsWithHistograms("serverStatus.someFeature", m, nil, false, true))
	assert.NotContains(t, metricsByName, "mongodb_ss_someFeature_waitTimeMicros_lowerBound")
	bucketCounts, ok := metricsByName["mongodb_ss_someFeature_waitTimeMicros_count"]
	require.True(t, ok)
	assert.Equal(t, map[string]float64{"0": 5, "100": 9}, valuesByLabel(bucketCounts, histogramBoundLabel))

	assert.ElementsMatch(t, []string{"mongodb_ss_someFeature_processing"},
		gatheredMetricNames(t, makeMetrics("serverStatus.someFeature", m, nil, false)))
}

// Only the buckets are gated by includeHistograms. A node named "histogram" that holds
// something else must be collected like any other node.
func TestNonBucketHistogramNodeIsNotSkipped(t *testing.T) {
	t.Parallel()

	metrics := makeMetrics("serverStatus.someFeature", bson.M{
		"histogram": bson.M{
			"enabled":   int64(1),
			"sizeBytes": int64(42),
		},
	}, nil, false)

	assert.ElementsMatch(t, []string{
		"mongodb_ss_someFeature_histogram_enabled",
		"mongodb_ss_someFeature_histogram_sizeBytes",
	}, gatheredMetricNames(t, metrics))
}

// serverStatus.opLatencies exposes its buckets under "histogram" with a "micros" boundary,
// which used to be flattened into one metric per bucket sharing the same name and labels.
func TestOpLatenciesHistogramMetricsDoNotCollide(t *testing.T) {
	t.Parallel()

	metrics := makeMetricsWithHistograms("serverStatus", bson.M{
		"opLatencies": bson.M{
			"reads": bson.M{
				"latency": int64(120),
				"ops":     int64(4),
				"histogram": primitive.A{
					bson.M{"micros": int64(1), "count": int64(3)},
					bson.M{"micros": int64(2048), "count": int64(7)},
				},
			},
		},
	}, nil, false, true)

	metricsByName := gatherMetrics(t, metrics)

	assert.NotContains(t, metricsByName, "mongodb_ss_opLatencies_reads_histogram_micros")

	bucketCounts, ok := metricsByName["mongodb_ss_opLatencies_reads_histogram_count"]
	require.True(t, ok)
	assert.Len(t, bucketCounts.GetMetric(), 2)

	assert.Equal(t, map[string]float64{
		"1":    3,
		"2048": 7,
	}, valuesByLabel(bucketCounts, histogramBoundLabel))
}

// The bucket metrics carry the "mongodb_ss_opLatencies" prefix that specialConversions and the
// v1 conversions match on, and compatibleMode exports a second series set from the same raw
// metric. Neither may rename the buckets onto the op_type series.
func TestOpLatenciesHistogramMetricsInCompatibleMode(t *testing.T) {
	t.Parallel()

	metrics := makeMetricsWithHistograms("serverStatus", bson.M{
		"opLatencies": bson.M{
			"reads": bson.M{
				"latency": int64(120),
				"ops":     int64(4),
				"histogram": primitive.A{
					bson.M{"micros": int64(1), "count": int64(3)},
					bson.M{"micros": int64(2048), "count": int64(7)},
				},
			},
		},
	}, nil, true, true)

	metricsByName := gatherMetrics(t, metrics)

	bucketCounts, ok := metricsByName["mongodb_ss_opLatencies_reads_histogram_count"]
	require.True(t, ok)
	assert.Equal(t, map[string]float64{
		"1":    3,
		"2048": 7,
	}, valuesByLabel(bucketCounts, histogramBoundLabel))

	// The buckets get no op_type series and no v1 compatible twin of their own.
	assert.Empty(t, labelValues(bucketCounts, "op_type"))
	assert.Equal(t, []string{"reads"}, labelValues(metricsByName["mongodb_ss_opLatencies_latency"], "op_type"))
	assert.Len(t, metricsByName["mongodb_mongod_op_latencies_latency_total"].GetMetric(), 1)
}

func TestOpLatenciesHistogramMetricsAreSkippedByDefault(t *testing.T) {
	t.Parallel()

	metrics := makeMetrics("serverStatus.opLatencies.reads", bson.M{
		"latency": int64(120),
		"histogram": primitive.A{
			bson.M{"micros": int64(1), "count": int64(3)},
			bson.M{"micros": int64(2048), "count": int64(7)},
		},
	}, nil, false)

	// The latency metric is renamed and labeled by specialConversions, the buckets are dropped.
	assert.Equal(t, []string{"mongodb_ss_opLatencies_latency"}, gatheredMetricNames(t, metrics))
}

func TestKeysCollidingAfterSanitizationStayDistinct(t *testing.T) {
	t.Parallel()

	labels := map[string]string{"cl_role": "shardsvr"}
	metricsByName := gatherMetrics(t, makeMetrics("systemMetrics.ethtool", bson.M{
		"ens192": bson.M{
			"     giant hdr": int64(11),
			"  giant hdr":    int64(22),
			"tx queue":       int64(33),
		},
	}, labels, false))

	assert.Equal(t, map[string]string{"cl_role": "shardsvr"}, labels)
	assert.Contains(t, metricsByName, "mongodb_sys_ethtool_ens192_tx_queue")

	collided, ok := metricsByName["mongodb_sys_ethtool_ens192_giant_hdr"]
	require.True(t, ok)
	assert.Equal(t, map[string]float64{
		"     giant hdr": 11,
		"  giant hdr":    22,
	}, valuesByLabel(collided, collisionLabel))
}

func TestCollidingFieldsShareOneDescriptor(t *testing.T) {
	t.Parallel()

	metrics := makeMetrics("systemMetrics.ethtool", bson.M{
		"ens192": bson.M{
			"giant hdr":  int64(11),
			"giant-hdr":  int64(22),
			"giant hdr#": int64(33),
		},
	}, nil, false)

	collided, ok := gatherMetrics(t, metrics)["mongodb_sys_ethtool_ens192_giant_hdr"]
	require.True(t, ok)
	assert.Equal(t, "systemMetrics.ethtool.ens192.giant hdr", collided.GetHelp())
	assert.ElementsMatch(t, []string{"giant hdr", "giant-hdr", "giant hdr#"},
		labelValues(collided, collisionLabel))
}

func TestSystemMetricsCollisionsFromFixture(t *testing.T) {
	t.Parallel()

	systemMetrics, ok := loadDiagnosticData83Fixture(t)["systemMetrics"].(bson.M)
	require.True(t, ok)

	labels := map[string]string{"cl_id": "", "cl_role": ""}
	metricsByName := gatherMetrics(t, makeMetrics("systemMetrics", systemMetrics, labels, false))

	collided, ok := metricsByName["mongodb_sys_ethtool_ens192_giant_hdr"]
	require.True(t, ok)
	assert.ElementsMatch(t, []string{"     giant hdr", "  giant hdr"},
		labelValues(collided, collisionLabel))

	unique, ok := metricsByName["mongodb_sys_ethtool_ens192_ucast_pkts_tx"]
	require.True(t, ok)
	assert.Empty(t, labelValues(unique, collisionLabel))
}

func TestDiagnosticData83Gathers(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name              string
		includeHistograms bool
	}{
		{name: "without histograms"},
		{name: "with histograms", includeHistograms: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			labels := map[string]string{"cl_id": "", "cl_role": ""}
			metricsByName := gatherMetrics(t, makeMetricsWithHistograms("",
				loadDiagnosticData83Fixture(t), labels, false, tc.includeHistograms))

			assert.Contains(t, metricsByName, "mongodb_sys_ethtool_ens192_giant_hdr")

			_, ok := metricsByName["mongodb_ss_metrics_query_cbr_histograms_micros_count"]
			assert.Equal(t, tc.includeHistograms, ok, "histogram buckets follow the flag")
		})
	}
}

// familyOf returns docs as the members of one family.
func familyOf(docs ...bson.M) []familyMember {
	family := make([]familyMember, 0, len(docs))
	for _, doc := range docs {
		family = append(family, familyMember{doc: doc})
	}

	return family
}

// groupOf returns what familyCollisions maps the canonical field and the other fields of a group of kind to.
func groupOf(kind fieldKind, canonical string, fields ...string) map[exportKey]collisionGroup {
	group := collisionGroup{canonicalField: canonical, fieldsDiffer: len(fields) > 0}
	want := map[exportKey]collisionGroup{{name: canonical, kind: kind}: group}
	for _, field := range fields {
		want[exportKey{name: field, kind: kind}] = group
	}

	return want
}

func TestFamilyCollisions(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		prefix string
		family []familyMember
		want   map[exportKey]collisionGroup
	}{
		{name: "distinct fields", prefix: "systemMetrics.", family: familyOf(bson.M{"a b": int64(1), "c d": int64(2), "a_c": int64(3)})},
		{
			name:   "whitespace",
			prefix: "systemMetrics.",
			family: familyOf(bson.M{"a b": int64(1), "a_b": int64(2), "other": int64(3)}),
			want:   groupOf(exportsMetric, "a b", "a_b"),
		},
		{
			name:   "trailing special character",
			prefix: "systemMetrics.ethtool.ens192.",
			family: familyOf(bson.M{"giant hdr": int64(1), "giant hdr#": int64(2)}),
			want:   groupOf(exportsMetric, "giant hdr", "giant hdr#"),
		},
		{name: "underscore run", prefix: "systemMetrics.", family: familyOf(bson.M{"a__b": int64(1), "a_b": int64(2)}), want: groupOf(exportsMetric, "a__b", "a_b")},
		{name: "documents and arrays", prefix: "systemMetrics.", family: familyOf(bson.M{"a b": bson.M{}, "a_b": primitive.A{}}), want: groupOf(exportsSubtree, "a b", "a_b")},
		{name: "documents whose children share names", prefix: "systemMetrics.", family: familyOf(bson.M{"a": bson.M{}, "a__": bson.M{}}), want: groupOf(exportsSubtree, "a", "a__")},
		{
			name:   "one field under documents that collided",
			prefix: "systemMetrics.a b.",
			family: []familyMember{{doc: bson.M{"x": int64(1)}, collisionPath: []string{"a b"}}, {doc: bson.M{"x": int64(2)}, collisionPath: []string{"a_b"}}},
			want:   groupOf(exportsMetric, "x"),
		},
		{name: "document and metric", prefix: "systemMetrics.", family: familyOf(bson.M{"a b": bson.M{"x": int64(1)}, "a_b": int64(2)})},
		{name: "text and metric", prefix: "systemMetrics.", family: familyOf(bson.M{"a b": "text", "a_b": int64(2)})},
		{name: "metrics exported as a label value", prefix: "systemMetrics.disks.", family: familyOf(bson.M{"a b": int64(1), "a_b": int64(2)})},
		{
			name:   "documents next to metrics exported as a label value",
			prefix: "systemMetrics.disks.",
			family: familyOf(bson.M{"dm-0": bson.M{}, "dm_0": bson.M{}}),
			want:   groupOf(exportsSubtree, "dm-0", "dm_0"),
		},
		{name: "documents exported as a label value", prefix: "collstats.storageStats.indexDetails.", family: familyOf(bson.M{"a.b_1": bson.M{}, "a_b_1": bson.M{}})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tc.want, familyCollisions(tc.prefix, tc.family, false))
		})
	}
}

func TestHistogramCollisions(t *testing.T) {
	t.Parallel()

	buckets := primitive.A{bson.M{"lowerBound": int64(0), "count": int64(1)}}
	underCollidingDocuments := []familyMember{
		{doc: bson.M{"histogram": buckets}, path: "systemMetrics.a b", collisionPath: []string{"a b"}},
		{doc: bson.M{"histogram": buckets}, path: "systemMetrics.a_b", collisionPath: []string{"a_b"}},
	}
	nextToEmptyArray := []familyMember{{doc: bson.M{"histogram": buckets, ".histogram": primitive.A{}}, path: "systemMetrics"}}

	assert.Equal(t, groupOf(exportsHistogram, "histogram"), familyCollisions("systemMetrics.a b.", underCollidingDocuments, true))
	assert.Nil(t, familyCollisions("systemMetrics.a b.", underCollidingDocuments, false))
	assert.Nil(t, familyCollisions("systemMetrics.", nextToEmptyArray, true))
}

// labellingCase is a document under systemMetrics with one series whose help and collision labels are checked.
type labellingCase struct {
	name       string
	doc        bson.M
	histograms bool
	family     string
	help       string
	want       map[string]float64
}

func (tc labellingCase) check(t *testing.T) {
	t.Helper()

	family, ok := gatherMetrics(t, makeMetricsWithHistograms("systemMetrics", tc.doc, nil, false, tc.histograms))[tc.family]
	require.True(t, ok)
	assert.Equal(t, tc.help, family.GetHelp())
	if tc.want == nil {
		assert.Empty(t, labelValues(family, collisionLabel))

		return
	}
	assert.Equal(t, tc.want, valuesByLabel(family, collisionLabel))
}

func TestOnlyCollidingSeriesAreLabelled(t *testing.T) {
	t.Parallel()

	for _, tc := range []labellingCase{
		{
			name:   "documents without a child in common",
			doc:    bson.M{"a b": bson.M{"x": int64(1)}, "a_b": bson.M{"y": int64(2)}},
			family: "mongodb_sys_a_b_y",
			help:   "systemMetrics.a_b.y",
		},
		{
			name:   "array without documents",
			doc:    bson.M{"a b": primitive.A{int64(1)}, "a_b": bson.M{"x": int64(2)}},
			family: "mongodb_sys_a_b_x",
			help:   "systemMetrics.a_b.x",
		},
		{
			name:   "documents differing in a trailing underscore run",
			doc:    bson.M{"a": bson.M{"x": int64(1)}, "a__": bson.M{"x": int64(2)}},
			family: "mongodb_sys_a_x",
			help:   "systemMetrics.a.x",
			want:   map[string]float64{"a": 1, "a__": 2},
		},
		{
			name:   "documents two levels below colliding fields",
			doc:    bson.M{"a b": bson.M{"x": bson.M{"y": int64(1)}}, "a_b": bson.M{"x": bson.M{"y": int64(2)}}},
			family: "mongodb_sys_a_b_x_y",
			help:   "systemMetrics.a b.x.y",
			want:   map[string]float64{"a b": 1, "a_b": 2},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			tc.check(t)
		})
	}
}

func TestOnlyCollidingHistogramsAreLabelled(t *testing.T) {
	t.Parallel()

	bucket := func(count int64) primitive.A { return primitive.A{bson.M{"lowerBound": int64(0), "count": count}} }

	for _, tc := range []labellingCase{
		{
			name:   "skipped histogram",
			doc:    bson.M{"histogram": bucket(1), "histogram#": bson.M{"x": int64(7)}},
			family: "mongodb_sys_histogram_x",
			help:   "systemMetrics.histogram#.x",
		},
		{
			name:       "histograms under documents that collided",
			doc:        bson.M{"a b": bson.M{"histogram": bucket(1)}, "a_b": bson.M{"histogram": bucket(2)}},
			histograms: true,
			family:     "mongodb_sys_a_b_histogram_count",
			help:       "systemMetrics.a b.histogram.count",
			want:       map[string]float64{"a b": 1, "a_b": 2},
		},
		{
			name:       "histograms differing in a trailing underscore run",
			doc:        bson.M{"histograms": bson.M{"a": bucket(1), "a__": bucket(2)}},
			histograms: true,
			family:     "mongodb_sys_histograms_a_count",
			help:       "systemMetrics.histograms.a.count",
			want:       map[string]float64{"a": 1, "a__": 2},
		},
		{
			name:       "histogram next to an empty array",
			doc:        bson.M{"histogram": bucket(1), ".histogram": primitive.A{}},
			histograms: true,
			family:     "mongodb_sys_histogram_count",
			help:       "systemMetrics.histogram.count",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			tc.check(t)
		})
	}
}

func TestFieldsExportedAsLabelValuesAreNotIndexed(t *testing.T) {
	t.Parallel()

	metrics := makeMetrics("collstats.storageStats", bson.M{
		"indexSizes": bson.M{
			"sized.field_1": int64(11),
			"sized_field_1": int64(22),
			"c_1":           int64(33),
		},
	}, nil, false)

	sizes, ok := gatherMetrics(t, metrics)["mongodb_collstats_storageStats_indexSizes"]
	require.True(t, ok)
	assert.ElementsMatch(t, []string{"sized.field_1", "sized_field_1", "c_1"}, labelValues(sizes, "index_name"))
	assert.Empty(t, labelValues(sizes, collisionLabel))

	_, cached := prometheusizeCache.Load("collstats.storageStats.indexSizes.sized.field_1")
	assert.False(t, cached, "index names never become a metric name")
}

func TestCollidingDocumentsNextToLabelValues(t *testing.T) {
	t.Parallel()

	metricsByName := gatherMetrics(t, makeMetrics("systemMetrics", bson.M{
		"disks": bson.M{
			"dm-0": bson.M{"reads": int64(1)},
			"dm_0": bson.M{"reads": int64(2)},
			"sda":  bson.M{"reads": int64(3)},
		},
	}, nil, false))

	collided, ok := metricsByName["mongodb_sys_disks_dm_0_reads"]
	require.True(t, ok)
	assert.Equal(t, map[string]float64{"dm-0": 1, "dm_0": 2}, valuesByLabel(collided, collisionLabel))

	unique, ok := metricsByName["mongodb_sys_disks_sda_reads"]
	require.True(t, ok)
	assert.Empty(t, labelValues(unique, collisionLabel))
}

func TestFieldsOfDifferentKindsDoNotCollide(t *testing.T) {
	t.Parallel()

	metricsByName := gatherMetrics(t, makeMetrics("systemMetrics.ethtool", bson.M{
		"eth0": bson.M{
			"a b": bson.M{"x": int64(1)},
			"a_b": int64(2),
			"c d": "text",
			"c_d": int64(3),
		},
	}, nil, false))

	for name, help := range map[string]string{
		"mongodb_sys_ethtool_eth0_a_b":   "systemMetrics.ethtool.eth0.a_b",
		"mongodb_sys_ethtool_eth0_a_b_x": "systemMetrics.ethtool.eth0.a b.x",
		"mongodb_sys_ethtool_eth0_c_d":   "systemMetrics.ethtool.eth0.c_d",
	} {
		family, ok := metricsByName[name]
		require.True(t, ok, name)
		assert.Equal(t, help, family.GetHelp(), name)
		assert.Empty(t, labelValues(family, collisionLabel), name)
	}
}

func TestHistogramChecksUseTheRealField(t *testing.T) {
	t.Parallel()

	buckets := []any{
		bson.M{"lowerBound": int64(0), "count": int64(1)},
		bson.M{"lowerBound": int64(1024), "count": int64(2)},
	}

	for _, tc := range []struct {
		name              string
		micros            any
		includeHistograms bool
		buckets           int
	}{
		{name: "without histograms", micros: primitive.A(buckets)},
		{name: "with histograms", micros: primitive.A(buckets), includeHistograms: true, buckets: 2},
		{name: "plain array with histograms", micros: buckets, includeHistograms: true, buckets: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			doc := bson.M{"#histograms": bson.M{"x": int64(1)}, "histograms": bson.M{"micros": tc.micros}}
			metricsByName := gatherMetrics(t, makeMetricsWithHistograms("serverStatus.metrics.query.cbr",
				doc, nil, false, tc.includeHistograms))

			assert.Contains(t, metricsByName, "mongodb_ss_metrics_query_cbr_histograms_x")
			assert.NotContains(t, metricsByName, "mongodb_ss_metrics_query_cbr_histograms_micros_lowerBound")
			assert.Len(t, metricsByName["mongodb_ss_metrics_query_cbr_histograms_micros_count"].GetMetric(), tc.buckets)
		})
	}
}

func TestCollidingFieldsSkipTheSpecialConversions(t *testing.T) {
	t.Parallel()

	metricsByName := gatherMetrics(t, makeMetrics("serverStatus.opLatencies", bson.M{
		"reads":  bson.M{"ops": int64(1), "ops#": int64(2)},
		"writes": bson.M{"ops": int64(3)},
	}, nil, false))

	collided, ok := metricsByName["mongodb_ss_opLatencies_reads_ops"]
	require.True(t, ok)
	assert.Equal(t, map[string]float64{"ops": 1, "ops#": 2}, valuesByLabel(collided, collisionLabel))

	converted, ok := metricsByName["mongodb_ss_opLatencies_ops"]
	require.True(t, ok)
	assert.Equal(t, map[string]float64{"writes": 3}, valuesByLabel(converted, "op_type"))
}

func TestCollidingFieldsSkipTheCompatibleConversions(t *testing.T) {
	t.Parallel()

	metricsByName := gatherMetrics(t, makeMetrics("serverStatus.wiredTiger", bson.M{
		"cache": bson.M{"bytes read into cache": int64(1), "bytes read into cache#": int64(2), "bytes written from cache": int64(3)},
	}, nil, true))

	collided, ok := metricsByName["mongodb_ss_wt_cache_bytes_read_into_cache"]
	require.True(t, ok)
	assert.Equal(t, map[string]float64{"bytes read into cache": 1, "bytes read into cache#": 2}, valuesByLabel(collided, collisionLabel))

	converted, ok := metricsByName["mongodb_mongod_wiredtiger_cache_bytes_total"]
	require.True(t, ok)
	assert.Equal(t, []string{"written"}, labelValues(converted, "type"))
}

func TestNestedCollisionsStayDistinct(t *testing.T) {
	t.Parallel()

	metricsByName := gatherMetrics(t, makeMetrics("systemMetrics.ethtool", bson.M{
		"a":  bson.M{".x": int64(1), "x": int64(2)},
		"a.": bson.M{"x": int64(3), ".x": int64(4)},
	}, nil, false))

	collided, ok := metricsByName["mongodb_sys_ethtool_a_x"]
	require.True(t, ok)
	assert.Equal(t, map[string]float64{
		`"a".".x"`:  1,
		`"a"."x"`:   2,
		`"a."."x"`:  3,
		`"a.".".x"`: 4,
	}, valuesByLabel(collided, collisionLabel))
}

func TestCollisionLabelsCoverTheWholeFamily(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		prefix string
		doc    bson.M
		family string
		fields []string
	}{
		{
			name:   "collision in one array entry only",
			prefix: "replSetGetStatus",
			doc: bson.M{"members": primitive.A{
				bson.M{"name": "rs1", "a b": int64(1), "a_b": int64(2)},
				bson.M{"name": "rs2", "a b": int64(3)},
			}},
			family: "mongodb_rs_members_a_b",
			fields: []string{"a b", "a_b", "a b"},
		},
		{
			name:   "field without a metric value",
			prefix: "replSetGetStatus",
			doc: bson.M{"members": primitive.A{
				bson.M{"name": "rs1", "a b": "text", "a_b": int64(2)},
				bson.M{"name": "rs2", "a_b": int64(3)},
			}},
			family: "mongodb_rs_members_a_b",
		},
		{
			name:   "collision in a document nested in one array entry only",
			prefix: "replSetGetStatus",
			doc: bson.M{"members": primitive.A{
				bson.M{"name": "rs1", "stats": bson.M{"a b": int64(1), "a_b": int64(2)}},
				bson.M{"name": "rs2", "stats": bson.M{"a b": int64(3)}},
			}},
			family: "mongodb_rs_members_stats_a_b",
			fields: []string{"a b", "a_b", "a b"},
		},
		{
			name:   "collision in one document exported under a label value only",
			prefix: "collstats.storageStats",
			doc: bson.M{"indexDetails": bson.M{
				"_id_": bson.M{"a b": int64(1), "a_b": int64(2)},
				"b_1":  bson.M{"a b": int64(3)},
			}},
			family: "mongodb_collstats_storageStats_indexDetails_index_name_a_b",
			fields: []string{"a b", "a_b", "a b"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			family, ok := gatherMetrics(t, makeMetrics(tc.prefix, tc.doc, nil, false))[tc.family]
			require.True(t, ok)
			assert.ElementsMatch(t, tc.fields, labelValues(family, collisionLabel))
		})
	}
}

func TestKeysMayCollide(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		docs []bson.M
		want bool
	}{
		{name: "distinct words", docs: []bson.M{{"bytes read into cache": 1, "bytes written from cache": 2}}},
		{name: "same key in every member", docs: []bson.M{{"a b": 1}, {"a b": 2}}},
		{name: "different case", docs: []bson.M{{"a b": 1, "A b": 2}}},
		{name: "groups split differently", docs: []bson.M{{"ab c": 1, "a bc": 2}}},
		{name: "whitespace", docs: []bson.M{{"  giant hdr": 1, "     giant hdr": 2}}, want: true},
		{name: "underscore", docs: []bson.M{{"a b": 1, "a_b": 2}}, want: true},
		{name: "underscore run", docs: []bson.M{{"a__b": 1, "a_b": 2}}, want: true},
		{name: "trailing special character", docs: []bson.M{{"giant hdr": 1, "giant hdr#": 2}}, want: true},
		{name: "across members", docs: []bson.M{{"a b": 1}, {"a-b": 2}}, want: true},
		{name: "dot", docs: []bson.M{{"wiredTiger.x": 1}}, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tc.want, keysMayCollide(familyOf(tc.docs...)))
		})
	}
}

func FuzzKeysMayCollide(f *testing.F) {
	for _, keys := range [][2]string{
		{"a b", "a_b"},
		{"  giant hdr", "     giant hdr"},
		{"a__b", "a_b"},
		{"giant hdr", "giant hdr#"},
		{"_a", "a"},
		{"a", "a__"},
		{"wiredTiger.x", "wt_x"},
		{"říká", "_k_"},
	} {
		f.Add(keys[0], keys[1])
	}

	f.Fuzz(func(t *testing.T, k1, k2 string) {
		if k1 == k2 || keysMayCollide(familyOf(bson.M{k1: 1, k2: 2})) {
			return
		}

		for _, prefix := range []string{"", "serverStatus.", "systemMetrics.ethtool.eth0."} {
			assert.NotEqual(t, prometheusize(prefix+k1), prometheusize(prefix+k2), prefix)
		}
	})
}

func TestAsMetricMapHandlesBSONM(t *testing.T) {
	t.Parallel()

	bucket, ok := asMetricMap(bson.M{"lowerBound": int64(1024), "count": int64(7)})

	assert.True(t, ok)
	assert.Equal(t, int64(1024), bucket["lowerBound"])
	assert.Equal(t, int64(7), bucket["count"])
}

// MongoDB 8.3 added a histogram to serverStatus().opLatencies. Its buckets are keyed by
// "micros" rather than "lowerBound", and the field is spelled "histogram" rather than
// "histograms", so neither the bucket shape nor the path was recognised: every bucket
// produced the same series and the registry rejected all but the first, one error per
// bucket per scrape.
func TestOpLatenciesHistogramBucketsDoNotCollide(t *testing.T) {
	t.Parallel()

	metrics := makeMetricsWithHistograms("serverStatus.opLatencies.commands", bson.M{
		"histogram": primitive.A{
			bson.M{"micros": int64(8), "count": int64(3)},
			bson.M{"micros": int64(64), "count": int64(7)},
			bson.M{"micros": int64(512), "count": int64(11)},
		},
		"latency": int64(1234),
		"ops":     int64(5),
	}, nil, true, true)

	reg := prometheus.NewPedanticRegistry()
	reg.MustRegister(staticCollector(metrics))

	gatheredMetrics, err := reg.Gather()
	require.NoError(t, err, "metrics with the same name and labels must not be exported")

	metricsByName := make(map[string]*dto.MetricFamily, len(gatheredMetrics))
	for _, metric := range gatheredMetrics {
		metricsByName[metric.GetName()] = metric
	}

	// The bucket bound is a label, not a measurement of its own.
	assert.NotContains(t, metricsByName, "mongodb_ss_opLatencies_commands_histogram_micros")

	bucketCounts, ok := metricsByName["mongodb_ss_opLatencies_commands_histogram_count"]
	if !assert.True(t, ok) {
		return
	}

	valuesByBound := make(map[string]float64, len(bucketCounts.GetMetric()))
	for _, metric := range bucketCounts.GetMetric() {
		valuesByBound[metricLabels(metric)["lower_bound"]] = metric.GetCounter().GetValue()
	}

	assert.Equal(t, map[string]float64{
		"8":   3,
		"64":  7,
		"512": 11,
	}, valuesByBound)

	// Siblings of the histogram are still reported. nodeToPDMetrics turns the op name into a
	// label for these, which is why they are not scoped by "commands" the way the bucket
	// counts are.
	assert.Contains(t, metricsByName, "mongodb_ss_opLatencies_latency")
	assert.Contains(t, metricsByName, "mongodb_ss_opLatencies_ops")
}

// The singular spelling is gated like the plural one, so enabling histograms stays the one
// switch that decides whether bucket series are exported.
func TestOpLatenciesHistogramSkippedByDefault(t *testing.T) {
	t.Parallel()

	metrics := makeMetrics("serverStatus.opLatencies.commands", bson.M{
		"histogram": primitive.A{
			bson.M{"micros": int64(8), "count": int64(3)},
		},
		"ops": int64(5),
	}, nil, true)

	for _, metric := range metrics {
		assert.NotContains(t, metric.Desc().String(), "histogram")
	}
}

// MongoDB 9.0 added queue wait time histograms to serverStatus().queues and to the
// wiredTiger.concurrentTransactions section of getDiagnosticData. They are arrays of
// lowerBound buckets on a path with no "histogram" in it, so every bucket produced the
// same series and the registry rejected all but the first.
func TestQueueWaitTimeHistogram(t *testing.T) {
	t.Parallel()

	const prefix = "serverStatus.queues.execution.read.normalPriority"
	m := bson.M{
		"queueWaitTimeMicros": primitive.A{
			bson.M{"lowerBound": int64(0), "count": int64(291)},
			bson.M{"lowerBound": int64(1), "count": int64(2)},
			bson.M{"lowerBound": int64(10), "count": int64(0)},
		},
		"processing": int64(1),
	}

	t.Run("buckets do not collide", func(t *testing.T) {
		t.Parallel()

		reg := prometheus.NewPedanticRegistry()
		reg.MustRegister(staticCollector(makeMetricsWithHistograms(prefix, m, nil, true, true)))

		gatheredMetrics, err := reg.Gather()
		require.NoError(t, err, "metrics with the same name and labels must not be exported")

		metricsByName := make(map[string]*dto.MetricFamily, len(gatheredMetrics))
		for _, metric := range gatheredMetrics {
			metricsByName[metric.GetName()] = metric
		}

		assert.NotContains(t, metricsByName, "mongodb_ss_wt_concurrentTransactions_read_normalPriority_queueWaitTimeMicros_lowerBound")

		bucketCounts, ok := metricsByName["mongodb_ss_wt_concurrentTransactions_read_normalPriority_queueWaitTimeMicros_count"]
		if !assert.True(t, ok) {
			return
		}

		valuesByBound := make(map[string]float64, len(bucketCounts.GetMetric()))
		for _, metric := range bucketCounts.GetMetric() {
			valuesByBound[metricLabels(metric)["lower_bound"]] = metric.GetCounter().GetValue()
		}
		assert.Equal(t, map[string]float64{"0": 291, "1": 2, "10": 0}, valuesByBound)

		assert.Contains(t, metricsByName, "mongodb_ss_wt_concurrentTransactions_read_normalPriority_processing")
	})

	t.Run("skipped by default", func(t *testing.T) {
		t.Parallel()

		metrics := makeMetrics(prefix, m, nil, true)
		require.NotEmpty(t, metrics)
		for _, metric := range metrics {
			assert.NotContains(t, metric.Desc().String(), "queueWaitTimeMicros")
		}
	})
}

func TestInvalidMetricErrorNamesField(t *testing.T) {
	t.Parallel()

	doc := bson.M{"wiredTiger": bson.M{"size": primitive.NewDecimal128(0, 1)}}

	metrics := makeMetrics("serverStatus", doc, nil, false)
	require.Len(t, metrics, 1)

	err := metrics[0].Desc().Err()
	require.ErrorIs(t, err, errCannotHandleType)
	require.ErrorContains(t, err, "serverStatus.wiredTiger.size: primitive.Decimal128")

	metrics = appendMetricValue(nil, "serverStatus.", "uptime", 1, map[string]string{"__reserved": "value"}, false)
	require.Len(t, metrics, 1)
	assert.ErrorContains(t, metrics[0].Desc().Err(), "serverStatus.uptime: ")
}
