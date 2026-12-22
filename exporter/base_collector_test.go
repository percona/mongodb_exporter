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
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/prometheus/common/promslog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/integration/mtest"
	"go.mongodb.org/mongo-driver/mongo/options"
)

func TestBaseCollectorDropsOnlyInvalidMetrics(t *testing.T) {
	t.Parallel()

	invalid := prometheus.NewInvalidMetric(prometheus.NewInvalidDesc(ErrInvalidOrMissingInprogEntry), ErrInvalidOrMissingInprogEntry)
	valid := prometheus.MustNewConstMetric(prometheus.NewDesc("valid", "A valid metric", nil, nil), prometheus.GaugeValue, 1)

	var logs bytes.Buffer

	base := newBaseCollector(nil, slog.New(slog.NewTextHandler(&logs, nil)))

	descs := make(chan *prometheus.Desc, 2)
	base.describe(descs, func(ch chan<- prometheus.Metric) {
		ch <- invalid
		ch <- valid
	})
	close(descs)

	require.Len(t, descs, 1)
	assert.Equal(t, valid.Desc(), <-descs)

	metrics := make(chan prometheus.Metric, 2)
	base.Collect(metrics)
	close(metrics)

	require.Len(t, metrics, 1)
	assert.Equal(t, valid, <-metrics)

	assert.Contains(t, logs.String(), ErrInvalidOrMissingInprogEntry.Error())
	assert.NotContains(t, logs.String(), ".go:", "the log line must not carry a stack trace")
}

func TestCollectorUnexpectedReplyIsLoggedOnce(t *testing.T) {
	t.Parallel()

	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))

	tests := []struct {
		name      string
		reply     bson.D
		collector func(client *mongo.Client, logger *slog.Logger) prometheus.Collector
		served    string
	}{
		{
			name:  "fcv version is not a number",
			reply: bson.D{{Key: "ok", Value: 1}, {Key: "featureCompatibilityVersion", Value: bson.D{{Key: "version", Value: "unknown"}}}},
			collector: func(client *mongo.Client, logger *slog.Logger) prometheus.Collector {
				return newFeatureCompatibilityCollector(t.Context(), client, logger)
			},
			served: "collector_scrape_time_ms",
		},
		{
			name:  "currentop inprog is not an array",
			reply: bson.D{{Key: "ok", Value: 1}, {Key: "inprog", Value: "unknown"}, {Key: "fsyncLock", Value: true}},
			collector: func(client *mongo.Client, logger *slog.Logger) prometheus.Collector {
				return newCurrentopCollector(t.Context(), client, logger, false, new(labelsGetterMock), "1s")
			},
			served: "mongodb_currentop_fsync_lock_state",
		},
	}

	for _, test := range tests {
		mt.Run(test.name, func(mt *mtest.T) {
			mt.AddMockResponses(test.reply)

			var logs bytes.Buffer

			registry := prometheus.NewRegistry()
			require.NoError(mt, registry.Register(test.collector(mt.Client, slog.New(slog.NewTextHandler(&logs, nil)))))

			count, err := testutil.GatherAndCount(registry, test.served)
			require.NoError(mt, err)
			assert.Equal(mt, 1, count)
			assert.Equal(mt, 1, strings.Count(logs.String(), "level=ERROR"), logs.String())
		})
	}
}

// A collector whose command fails must not take mongodb_up and the rest of the scrape down with it.
func TestCollectorCommandErrorKeepsScrapeServing(t *testing.T) {
	t.Parallel()

	clientOpts := options.Client().ApplyURI("mongodb://127.0.0.1:1").
		SetDirect(true).
		SetServerSelectionTimeout(upProbeTimeout)

	client, err := mongo.Connect(t.Context(), clientOpts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Disconnect(context.Background()) })

	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))

	registry := prometheus.NewRegistry()
	registry.MustRegister(newGeneralCollector(t.Context(), client, typeMongod, promslog.NewNopLogger()))
	require.NoError(t, registry.Register(newFeatureCompatibilityCollector(t.Context(), client, logger)))
	require.NoError(t, registry.Register(newTopCollector(t.Context(), client, logger, new(labelsGetterMock))))
	require.NoError(t, registry.Register(newCurrentopCollector(t.Context(), client, logger, false, new(labelsGetterMock), "")))

	expected := strings.NewReader(`
# HELP mongodb_up Whether MongoDB is up.
# TYPE mongodb_up gauge
mongodb_up{cluster_role="mongod"} 0
`)
	require.NoError(t, testutil.GatherAndCompare(registry, expected, "mongodb_up"))

	families, err := registry.Gather()
	require.NoError(t, err)

	var timed []string

	for _, family := range families {
		if family.GetName() != "collector_scrape_time_ms" {
			continue
		}

		for _, metric := range family.GetMetric() {
			timed = append(timed, metricLabels(metric)["collector"])
		}
	}

	assert.Subset(t, timed, []string{"fcv", "top", "currentop"})

	assert.Equal(t, 3, strings.Count(logs.String(), "level=ERROR"), "each collector must log its failure once")
}
