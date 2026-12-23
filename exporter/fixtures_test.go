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
	"os"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
)

// diagnosticData83FixturePath is a getDiagnosticData reply of MongoDB 8.3.2, trimmed to the subtrees the tests need.
const diagnosticData83FixturePath = "testdata/get_diagnostic_data_8.3.json"

// loadDiagnosticData83Fixture reads the fixture as extended JSON, which decodes arrays to primitive.A as the driver does.
func loadDiagnosticData83Fixture(t *testing.T) bson.M {
	t.Helper()

	buf, err := os.ReadFile(diagnosticData83FixturePath)
	require.NoError(t, err)

	var m bson.M
	require.NoError(t, bson.UnmarshalExtJSON(buf, false, &m))

	return m
}

// gatherFamilies exports the metrics the way the registry does at scrape time, so
// duplicated series and inconsistent descriptors fail the test instead of the scrape.
func gatherFamilies(t *testing.T, metrics []prometheus.Metric) []*dto.MetricFamily {
	t.Helper()

	reg := prometheus.NewPedanticRegistry()
	require.NoError(t, reg.Register(staticCollector(metrics)), "descriptors must be consistent")

	families, err := reg.Gather()
	require.NoError(t, err, "metrics must be exported only once")

	return families
}

// gatherMetrics exports the metrics and indexes the families by name.
func gatherMetrics(t *testing.T, metrics []prometheus.Metric) map[string]*dto.MetricFamily {
	t.Helper()

	families := gatherFamilies(t, metrics)

	metricsByName := make(map[string]*dto.MetricFamily, len(families))
	for _, family := range families {
		metricsByName[family.GetName()] = family
	}

	return metricsByName
}

// gatheredMetricNames returns the exported metric names, in the order Gather sorts them.
func gatheredMetricNames(t *testing.T, metrics []prometheus.Metric) []string {
	t.Helper()

	families := gatherFamilies(t, metrics)

	names := make([]string, 0, len(families))
	for _, family := range families {
		names = append(names, family.GetName())
	}

	return names
}

// labelValues returns the value of the given label for every series of a metric family.
func labelValues(family *dto.MetricFamily, name string) []string {
	values := make([]string, 0, len(family.GetMetric()))
	for _, metric := range family.GetMetric() {
		for _, label := range metric.GetLabel() {
			if label.GetName() == name {
				values = append(values, label.GetValue())
			}
		}
	}

	return values
}

// valuesByLabel returns the value of every series of a metric family, keyed by its value of the given label.
func valuesByLabel(family *dto.MetricFamily, name string) map[string]float64 {
	values := make(map[string]float64, len(family.GetMetric()))
	for _, metric := range family.GetMetric() {
		for _, label := range metric.GetLabel() {
			if label.GetName() == name {
				value := metric.GetUntyped().GetValue()
				if counter := metric.GetCounter(); counter != nil {
					value = counter.GetValue()
				}
				values[label.GetValue()] = value
			}
		}
	}

	return values
}
