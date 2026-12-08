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
	"context"
	"log/slog"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/readpref"
)

// upProbeTimeout bounds the mongodb_up ping once the scrape's budget is spent.
// It fits within the --web.timeout-offset slack (1s by default).
const upProbeTimeout = 500 * time.Millisecond

// This collector is always enabled and collects general MongoDB connectivity status.
type generalCollector struct {
	ctx      context.Context
	base     *baseCollector
	nodeType mongoDBNodeType
}

// newGeneralCollector creates a collector for MongoDB connectivity status.
func newGeneralCollector(ctx context.Context, client *mongo.Client, nodeType mongoDBNodeType, logger *slog.Logger) *generalCollector {
	return &generalCollector{
		ctx:      ctx,
		nodeType: nodeType,
		base:     newBaseCollector(client, logger.With("collector", "general")),
	}
}

func (d *generalCollector) Describe(ch chan<- *prometheus.Desc) {
	// Not gated on the scrape's budget, so mongodb_up is reported even when setup spent it all.
	d.base.describe(ch, d.collect)
}

func (d *generalCollector) Collect(ch chan<- prometheus.Metric) {
	d.base.Collect(ch)
}

func (d *generalCollector) collect(ch chan<- prometheus.Metric) {
	defer measureCollectTime(ch, "mongodb", "general")()
	ch <- mongodbUpMetric(d.ctx, d.base.client, d.nodeType, d.base.logger)
}

func mongodbUpMetric(ctx context.Context, client *mongo.Client, nodeType mongoDBNodeType, log *slog.Logger) prometheus.Metric { //nolint:ireturn
	var value float64
	var clusterRole mongoDBNodeType

	if client != nil {
		// The driver fails a ping on a done context without sending it, so give the probe its own
		// deadline; 0 then means the server did not answer.
		probeCtx := ctx
		if ctx.Err() != nil {
			var cancel context.CancelFunc

			probeCtx, cancel = context.WithTimeout(context.WithoutCancel(ctx), upProbeTimeout)
			defer cancel()
		}

		err := client.Ping(probeCtx, readpref.PrimaryPreferred())
		if err == nil {
			value = 1
		} else {
			log.Error("error while checking mongodb connection, mongo_up will be set to 0", "error", err.Error())
		}
		switch nodeType { //nolint:exhaustive
		case typeShardServer:
			clusterRole = typeMongod
		default:
			clusterRole = nodeType
		}
	}

	labels := map[string]string{"cluster_role": string(clusterRole)}
	d := prometheus.NewDesc("mongodb_up", "Whether MongoDB is up.", nil, labels)

	return prometheus.MustNewConstMetric(d, prometheus.GaugeValue, value)
}

var _ prometheus.Collector = (*generalCollector)(nil)
