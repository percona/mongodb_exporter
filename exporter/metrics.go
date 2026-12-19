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
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pkg/errors"
	"github.com/prometheus/client_golang/prometheus"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
)

const (
	exporterPrefix = "mongodb_"

	// collisionLabel holds the field a series comes from when several fields share its metric name.
	collisionLabel = "metric_field"
)

type rawMetric struct {
	// Full Qualified Name
	fqName string
	// Help string
	help string
	// Label names
	ln []string
	// Label values
	lv []string
	// Metric value as float64
	val float64
	// Value type
	vt prometheus.ValueType
}

//nolint:gochecknoglobals
var (
	// Rules to shrink metric names
	// Please do not change the definitions order: rules are sorted by precedence.
	prefixes = [][]string{
		{"serverStatus.wiredTiger.transaction", "ss_wt_txn"},
		{"serverStatus.wiredTiger", "ss_wt"},
		{"serverStatus.queues.execution", "ss_wt_concurrentTransactions"},
		{"serverStatus", "ss"},
		{"replSetGetStatus", "rs"},
		{"systemMetrics", "sys"},
		{"local.oplog.rs.stats.wiredTiger", "oplog_stats_wt"},
		{"local.oplog.rs.stats.storageStats.wiredTiger", "oplog_stats_wt"},
		{"local.oplog.rs.stats", "oplog_stats"},
		{"local.oplog.rs.stats.storageStats", "oplog_stats"},
		{"collstats_storage.wiredTiger", "collstats_storage_wt"},
		{"collstats_storage.indexDetails", "collstats_storage_idx"},
		{"collStats.storageStats", "collstats_storage"},
		{"collStats.latencyStats", "collstats_latency"},
	}

	// This map is used to add labels to some specific metrics.
	// For example, the fields under the serverStatus.opcounters. structure have this
	// signature:
	//
	//    "opcounters": primitive.M{
	//        "insert":  int32(4),
	//        "query":   int32(2118),
	//        "update":  int32(14),
	//        "delete":  int32(22),
	//        "getmore": int32(9141),
	//        "command": int32(67923),
	//    },
	//
	// Applying the renaming rules, serverStatus will become ss but instead of having metrics
	// with the form ss.opcounters.<operation> where operation is each one of the fields inside
	// the structure (insert, query, update, etc), those keys will become labels for the same
	// metric name. The label name is defined as the value for each metric name in the map and
	// the value the label will have is the field name in the structure. Example.
	//
	//   mongodb_ss_opcounters{legacy_op_type="insert"} 4
	//   mongodb_ss_opcounters{legacy_op_type="query"} 2118
	//   mongodb_ss_opcounters{legacy_op_type="update"} 14
	//   mongodb_ss_opcounters{legacy_op_type="delete"} 22
	//   mongodb_ss_opcounters{legacy_op_type="getmore"} 9141
	//   mongodb_ss_opcounters{legacy_op_type="command"} 67923
	//
	nodeToPDMetrics = map[string]string{
		"collStats.storageStats.indexDetails.":                   "index_name",
		"globalLock.activeQueue.":                                "count_type",
		"globalLock.locks.":                                      "lock_type",
		"serverStatus.asserts.":                                  "assert_type",
		"serverStatus.connections.":                              "conn_type",
		"serverStatus.globalLock.currentQueue.":                  "count_type",
		"serverStatus.metrics.commands.":                         "cmd_name",
		"serverStatus.metrics.cursor.open.":                      "csr_type",
		"serverStatus.metrics.document.":                         "doc_op_type",
		"serverStatus.opLatencies.":                              "op_type",
		"serverStatus.opReadConcernCounters.":                    "concern_type",
		"serverStatus.opcounters.":                               "legacy_op_type",
		"serverStatus.opcountersRepl.":                           "legacy_op_type",
		"serverStatus.transactions.commitTypes.":                 "commit_type",
		"serverStatus.wiredTiger.concurrentTransactions.":        "txn_rw_type",
		"serverStatus.queues.execution.":                         "txn_rw_type",
		"serverStatus.wiredTiger.perf.":                          "perf_bucket",
		"systemMetrics.disks.":                                   "device_name",
		"collstats.storageStats.indexSizes.":                     "index_name",
		"config.transactions.stats.storageStats.indexSizes.":     "index_name",
		"config.image_collection.stats.storageStats.indexSizes.": "index_name",
	}

	// This map is used to add labels to some specific metrics.
	// The difference from the case above that it works with middle nodes in the structure.
	// For example, the fields under the storageStats.indexDetails. structure have this
	// signature:
	//
	//    "storageStats": primitive.M{
	//        "indexDetails": primitive.M{
	//            "_id_": primitive.M{
	//                "LSM": primitive.M{
	//                    "bloom filter false positives": int32(0),
	//                    "bloom filter hits":            int32(0),
	//                    "bloom filter misses":          int32(0),
	// ...
	//                },
	//				"block-manager": primitive.M{
	//                    "allocations requiring file extension": int32(0),
	// ...
	//                },
	// ...
	//            },
	//            "name_1": primitive.M{
	// ...
	//            },
	// ...
	//        },
	//    },
	//
	// Applying the renaming rules, storageStats will become storageStats but instead of having metrics
	// with the form storageStats.indexDetails.<index_name>.<metric_name> where index_name is each one of
	// the fields inside the structure (_id_, name_1, etc), those keys will become labels for the same
	// metric name. The label name is defined as the value for each metric name in the map and the value
	// the label will have is the field name in the structure. Example.
	//
	//   mongodb_storageStats_indexDetails_index_name_LSM_bloom_filter_false_positives{index_name="_id_"} 0
	keyNodesToLabels = map[string]string{
		"storageStats.indexDetails.":                               "index_name",
		"config.image_collection.stats.storageStats.indexDetails.": "index_name",
		"config.transactions.stats.storageStats.indexDetails.":     "index_name",
		"collstats.storageStats.indexDetails.":                     "index_name",
	}

	// Regular expressions used to make the metric name Prometheus-compatible
	// This variables are global to compile the regexps only once.
	specialCharsRe        = regexp.MustCompile(`[^a-zA-Z0-9_]+`)
	repeatedUnderscoresRe = regexp.MustCompile(`__+`)
	dollarRe              = regexp.MustCompile(`\_$`)
)

var prometheusizeCache = sync.Map{}

// prometheusize renames metrics by replacing some prefixes with shorter names
// replace special chars to follow Prometheus metric naming rules and adds the
// exporter name prefix.
func prometheusize(s string) string {
	if renamed, exists := prometheusizeCache.Load(s); exists {
		return renamed.(string)
	}
	backup := strings.Clone(s)

	for _, pair := range prefixes {
		if strings.HasPrefix(s, pair[0]+".") {
			s = pair[1] + strings.TrimPrefix(s, pair[0])
			break
		}
	}

	s = specialCharsRe.ReplaceAllString(s, "_")
	s = dollarRe.ReplaceAllString(s, "")
	s = repeatedUnderscoresRe.ReplaceAllString(s, "_")
	s = strings.TrimPrefix(s, "_")
	s = exporterPrefix + s

	prometheusizeCache.Store(backup, strings.Clone(s))

	return s
}

// nameAndLabel checks if there are predefined metric name and label for that metric or
// the standard metrics name should be used in place.
func nameAndLabel(prefix, name string) (string, string) {
	if label, ok := nodeToPDMetrics[prefix]; ok {
		return prometheusize(prefix), label
	}

	return prometheusize(prefix + name), ""
}

// makeRawMetric creates a Prometheus metric based on the parameters we collected by
// traversing the MongoDB structures returned by the collector functions.
func makeRawMetric(prefix, name string, value any, labels map[string]string) (*rawMetric, error) {
	f, err := asFloat64(value)
	if err != nil {
		return nil, err
	}
	if f == nil {
		return nil, nil
	}

	help := metricHelp(prefix, name)

	fqName, label := nameAndLabel(prefix, name)

	metricType := prometheus.UntypedValue

	// reservedPrefixes are used for metrics that might include the word ‘count’ in their name but are not actual counters.
	reservedPrefixes := []string{"collstats.storageStats.indexSizes."}
	if !slices.Contains(reservedPrefixes, prefix) && strings.HasSuffix(strings.ToLower(name), "count") {
		metricType = prometheus.CounterValue
	}

	rm := &rawMetric{
		fqName: fqName,
		help:   help,
		val:    *f,
		vt:     metricType,
		ln:     make([]string, 0, len(labels)),
		lv:     make([]string, 0, len(labels)),
	}

	// Add original labels to the metric
	for k, v := range labels {
		rm.ln = append(rm.ln, k)
		rm.lv = append(rm.lv, v)
	}

	// Add predefined label, if any
	if label != "" {
		rm.ln = append(rm.ln, label)
		rm.lv = append(rm.lv, name)
	}

	return rm, nil
}

func asFloat64(value any) (*float64, error) {
	var f float64
	switch v := value.(type) {
	case bool:
		if v {
			f = 1
		}
	case int:
		f = float64(v)
	case int32:
		f = float64(v)
	case int64:
		f = float64(v)
	case float32:
		f = float64(v)
	case float64:
		f = v
	case primitive.DateTime:
		f = float64(v)
	case primitive.Timestamp:
		f = float64(v.T)
	case primitive.A, primitive.ObjectID, primitive.Binary, string, []uint8, time.Time:
		return nil, nil
	default:
		return nil, errors.Wrapf(errCannotHandleType, "%T", v)
	}
	return &f, nil
}

func rawToPrometheusMetric(rm *rawMetric) (prometheus.Metric, error) {
	d := prometheus.NewDesc(rm.fqName, rm.help, rm.ln, nil)
	return prometheus.NewConstMetric(d, rm.vt, rm.val, rm.lv...)
}

// metricHelp builds the metric help.
// It is a very simple function, but the idea is if the future we want
// to improve the help somehow, there is only one place to change it for the real
// functions and for all the tests.
// Use only prefix or name but not both because 2 metrics cannot have same name but different help.
// For metrics where we labelize some keys, if we put the real metric name here it will be rejected
// by prometheus. For first level metrics, there is no prefix so we should use the metric name or
// the help would be empty.
func metricHelp(prefix, name string) string {
	if _, ok := nodeToPDMetrics[prefix]; ok {
		return strings.TrimSuffix(prefix, ".")
	}
	if prefix != "" {
		return prefix + name
	}

	return name
}

func makeMetrics(prefix string, m bson.M, labels map[string]string, compatibleMode bool) []prometheus.Metric {
	return makeMetricsWithHistograms(prefix, m, labels, compatibleMode, false)
}

func makeMetricsWithHistograms(prefix string, m bson.M, labels map[string]string, compatibleMode, includeHistograms bool) []prometheus.Metric {
	return makeFamilyMetrics(prefix, []familyMember{{doc: m, labels: labels, path: prefix}}, compatibleMode, includeHistograms)
}

// familyMember is a document whose fields are exported under the metric names of its family.
type familyMember struct {
	doc    bson.M
	labels map[string]string
	// path is where doc is in the reply; below a colliding field it differs from the family path.
	path string
	// collisionPath lists the colliding fields on the way to doc.
	collisionPath []string
}

// familyExport exports the documents of one family.
type familyExport struct {
	prefix            string
	colliding         map[exportKey]collisionGroup
	compatibleMode    bool
	includeHistograms bool
	metrics           []prometheus.Metric
	nextFamilies      map[string][]familyMember
}

// makeFamilyMetrics exports the documents of the family at path, then the families found under them.
func makeFamilyMetrics(path string, family []familyMember, compatibleMode, includeHistograms bool) []prometheus.Metric {
	prefix := withDot(path)
	e := familyExport{
		prefix:            prefix,
		colliding:         familyCollisions(prefix, family, includeHistograms),
		compatibleMode:    compatibleMode,
		includeHistograms: includeHistograms,
	}

	for _, member := range family {
		memberPrefix := prefix
		if member.path != path {
			memberPrefix = withDot(member.path)
		}

		for k, val := range member.doc {
			if isWiredTigerLSMStat(k) {
				continue
			}
			e.exportField(member, memberPrefix, k, val)
		}
	}

	res := e.metrics
	for nextPath, members := range e.nextFamilies {
		res = append(res, makeFamilyMetrics(nextPath, members, compatibleMode, includeHistograms)...)
	}

	return res
}

// exportField exports the field k of member, or adds the documents under it to the next families.
func (e *familyExport) exportField(member familyMember, memberPrefix, k string, val any) {
	fieldPath := memberPrefix + k
	if !e.includeHistograms && isHistogramPath(fieldPath) {
		return
	}

	name, collisionPath, collided := e.exportedName(member, k, fieldPath, val)
	nextPath := fieldPath
	if name != k || memberPrefix != e.prefix {
		nextPath = e.prefix + name
	}

	labels := member.labels
	if label, ok := keyNodesToLabels[e.prefix]; ok {
		labels = withLabel(labels, label, k)
		nextPath = e.prefix + label
		fieldPath = memberPrefix + label
	}

	seriesPrefix := memberPrefix
	seriesPath := fieldPath
	seriesLabels := labels
	if collided {
		seriesPrefix = e.prefix
		seriesPath = nextPath
		seriesLabels = withLabel(labels, collisionLabel, collisionLabelValue(collisionPath))
	}

	switch v := val.(type) {
	case bson.M, map[string]any:
		doc, _ := asMetricMap(v)
		e.addMembers(nextPath, familyMember{doc: doc, labels: labels, path: fieldPath, collisionPath: collisionPath})
	case primitive.A:
		if isHistogramBucketSlice(fieldPath, v) {
			e.metrics = append(e.metrics, processHistogramSlice(seriesPath, v, seriesLabels, e.compatibleMode)...)

			return
		}
		e.addMembers(nextPath, arrayMembers(v, labels, fieldPath, collisionPath)...)
	case []any:
		if isHistogramBucketSlice(fieldPath, v) {
			e.metrics = append(e.metrics, processHistogramSlice(seriesPath, v, seriesLabels, e.compatibleMode)...)
		}
	default:
		e.metrics = appendMetricValue(e.metrics, seriesPrefix, name, v, seriesLabels, e.compatibleMode)
	}
}

// exportedName returns the field the names of k are built from, its collision path, and whether it collided.
func (e *familyExport) exportedName(member familyMember, k, fieldPath string, val any) (string, []string, bool) {
	if e.colliding == nil {
		return k, member.collisionPath, false
	}

	group, ok := e.colliding[exportKey{name: k, kind: kindOf(fieldPath, val, e.includeHistograms)}]
	if !ok {
		return k, member.collisionPath, false
	}

	collisionPath := member.collisionPath
	if group.fieldsDiffer {
		collisionPath = append(slices.Clone(collisionPath), k)
	}

	return group.canonicalField, collisionPath, true
}

// addMembers adds members to the family at path.
func (e *familyExport) addMembers(path string, members ...familyMember) {
	if len(members) == 0 {
		return
	}

	if e.nextFamilies == nil {
		e.nextFamilies = make(map[string][]familyMember)
	}
	e.nextFamilies[path] = append(e.nextFamilies[path], members...)
}

// fieldKind is what a field exports under its own name.
type fieldKind int

const (
	exportsNothing fieldKind = iota
	exportsMetric
	exportsSubtree
	exportsHistogram
)

// exportKey is a name together with what it exports.
type exportKey struct {
	name string
	kind fieldKind
}

// kindOf returns what the field at fieldPath holding val exports under its own name, counting every scalar as a metric.
func kindOf(fieldPath string, val any, includeHistograms bool) fieldKind {
	if !includeHistograms && isHistogramPath(fieldPath) {
		return exportsNothing
	}

	switch v := val.(type) {
	case bson.M, map[string]any:
		return exportsSubtree
	case primitive.A:
		if isHistogramBucketSlice(fieldPath, v) {
			return exportsHistogram
		}

		return exportsSubtree
	case []any:
		if isHistogramBucketSlice(fieldPath, v) {
			return exportsHistogram
		}

		return exportsNothing
	default:
		return exportsMetric
	}
}

// collisionGroup is a set of fields of one family that are exported under one name.
type collisionGroup struct {
	// canonicalField is the lowest field of the group, which the shared name is built from.
	canonicalField string
	// fieldsDiffer is set when the group holds several fields, not one field under documents that collided.
	fieldsDiffer bool
}

// fieldSource is a field of the family members that share one collision path.
type fieldSource struct {
	pathID int
	field  string
}

// familyCollisions maps each field of a family whose name another source shares to the group of that name.
func familyCollisions(prefix string, family []familyMember, includeHistograms bool) map[exportKey]collisionGroup {
	_, keysAreLabelValues := keyNodesToLabels[prefix]
	if keysAreLabelValues || !mayCollide(family) {
		return nil
	}

	_, valueKeysAreLabelValues := nodeToPDMetrics[prefix]
	pathIDs := collisionPathIDs(family)
	sourcesByName := make(map[exportKey][]fieldSource, len(family[0].doc))
	for i, member := range family {
		memberPrefix := withDot(member.path)
		for k, val := range member.doc {
			if isWiredTigerLSMStat(k) {
				continue
			}
			kind := kindOf(memberPrefix+k, val, includeHistograms)
			if kind == exportsNothing || kind == exportsMetric && valueKeysAreLabelValues {
				continue
			}

			name := exportKey{name: emittedName(prefix, k, kind), kind: kind}
			source := fieldSource{pathID: pathIDs[i], field: k}
			if sources := sourcesByName[name]; !slices.Contains(sources, source) {
				sourcesByName[name] = append(sources, source)
			}
		}
	}

	var groups map[exportKey]collisionGroup
	for name, sources := range sourcesByName {
		if len(sources) > 1 {
			groups = addCollisions(groups, name.kind, exportingSources(name.kind, sources, family, pathIDs))
		}
	}

	return groups
}

// emittedName returns the name a field of kind is exported under, or for a document or an array the name its children share.
func emittedName(prefix, k string, kind fieldKind) string {
	switch kind {
	case exportsSubtree:
		return childName(prefix, k)
	case exportsHistogram:
		return prometheusize(prefix + k + ".count")
	case exportsNothing, exportsMetric:
	}

	return prometheusize(prefix + k)
}

// childName returns the metric name of a child of the document k, with x for the child's key.
func childName(prefix, k string) string {
	return prometheusize(prefix + k + ".x")
}

// exportingSources returns the sources of kind that export something: for a metric, a member with their collision path holding a value.
func exportingSources(kind fieldKind, sources []fieldSource, family []familyMember, pathIDs []int) []fieldSource {
	if kind != exportsMetric {
		return sources
	}

	var exporting []fieldSource
	for _, source := range sources {
		for i, member := range family {
			if pathIDs[i] == source.pathID && exportsValue(member.doc[source.field]) {
				exporting = append(exporting, source)

				break
			}
		}
	}

	return exporting
}

// exportsValue reports whether val becomes the value of a metric.
func exportsValue(val any) bool {
	f, _ := asFloat64(val)

	return f != nil
}

// addCollisions adds the fields of sources, which share one name of kind, to groups when they collide.
func addCollisions(groups map[exportKey]collisionGroup, kind fieldKind, sources []fieldSource) map[exportKey]collisionGroup {
	var fields []string
	for _, source := range sources {
		if !slices.Contains(fields, source.field) {
			fields = append(fields, source.field)
		}
	}

	if len(sources) <= 1 {
		return groups
	}

	walkedAsOneFamily := kind == exportsSubtree && len(fields) == 1
	if walkedAsOneFamily {
		return groups
	}

	if groups == nil {
		groups = make(map[exportKey]collisionGroup, len(fields))
	}
	group := collisionGroup{canonicalField: slices.Min(fields), fieldsDiffer: len(fields) > 1}
	for _, field := range fields {
		groups[exportKey{name: field, kind: kind}] = group
	}

	return groups
}

// mayCollide reports whether two fields of a family can share a name: under documents that collided, or by their keys.
func mayCollide(family []familyMember) bool {
	for _, member := range family[1:] {
		if !slices.Equal(member.collisionPath, family[0].collisionPath) {
			return true
		}
	}

	return keysMayCollide(family)
}

// collisionPathIDs numbers the members of a family by their collision path.
func collisionPathIDs(family []familyMember) []int {
	ids := make([]int, len(family))
	for i, member := range family {
		ids[i] = slices.IndexFunc(family[:i+1], func(other familyMember) bool {
			return slices.Equal(other.collisionPath, member.collisionPath)
		})
	}

	return ids
}

// keysMayCollide reports whether two keys of a family can share a metric name, which needs a dot or the same letter and digit groups.
func keysMayCollide(family []familyMember) bool {
	keysByGroups := make(map[uint64]string, len(family[0].doc))
	for _, member := range family {
		for k := range member.doc {
			if strings.Contains(k, ".") {
				return true
			}

			groups := alphanumericGroupsHash(k)
			other, seen := keysByGroups[groups]
			if seen && other != k {
				return true
			}
			keysByGroups[groups] = k
		}
	}

	return false
}

// alphanumericGroupsHash hashes the letter and digit groups of k, the part of a key that prometheusize keeps.
func alphanumericGroupsHash(k string) uint64 {
	const (
		fnvOffset = 14695981039346656037
		fnvPrime  = 1099511628211
	)

	h := uint64(fnvOffset)
	started, separated := false, false
	for i := range len(k) {
		c := k[i]
		if !isAlphanumeric(c) {
			separated = started

			continue
		}

		if separated {
			h = (h ^ '_') * fnvPrime
			separated = false
		}
		h = (h ^ uint64(c)) * fnvPrime
		started = true
	}

	return h
}

// isAlphanumeric reports whether c is an ASCII letter or digit.
func isAlphanumeric(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z'
}

// collisionLabelValue returns the colliding field, or each field of a nested collision quoted.
func collisionLabelValue(path []string) string {
	if len(path) == 1 {
		return path[0]
	}

	quoted := make([]string, len(path))
	for i, field := range path {
		quoted[i] = strconv.Quote(field)
	}

	return strings.Join(quoted, ".")
}

// withLabel returns a copy of labels with one more label set.
func withLabel(labels map[string]string, name, value string) map[string]string {
	extended := make(map[string]string, len(labels)+1)
	maps.Copy(extended, labels)
	extended[name] = value

	return extended
}

// withDot returns path followed by the dot that joins it with its fields, or nothing for the root.
func withDot(path string) string {
	if path == "" {
		return ""
	}

	return path + "."
}

// arrayMembers returns the documents of an array at path, such as replica set members, as members of its family.
func arrayMembers(v []any, commonLabels map[string]string, path string, collisionPath []string) []familyMember {
	members := make([]familyMember, 0, len(v))
	labels := make(map[string]string)
	maps.Copy(labels, commonLabels)

	for _, item := range v {
		s, ok := asMetricMap(item)
		if !ok {
			continue
		}

		// use the replicaset or server name as a label
		if name, ok := s["name"].(string); ok {
			labels["member_idx"] = name
		}
		if state, ok := s["stateStr"].(string); ok {
			labels["member_state"] = state
		}
		if host, ok := s["host"].(string); ok {
			labels["member_idx"] = host
		}

		members = append(members, familyMember{doc: s, labels: maps.Clone(labels), path: path, collisionPath: collisionPath})
	}

	return members
}

func appendMetricValue(metrics []prometheus.Metric, prefix, name string, value any, labels map[string]string, compatibleMode bool) []prometheus.Metric {
	rm, err := makeRawMetric(prefix, name, value, labels)
	if err != nil {
		invalidMetric := prometheus.NewInvalidMetric(prometheus.NewInvalidDesc(err), err)
		return append(metrics, invalidMetric)
	}

	// makeRawMetric returns a nil metric for some data types like strings
	// because we cannot extract data from all types
	if rm == nil {
		return metrics
	}

	rawMetrics := []*rawMetric{rm}
	_, skipConversions := labels[collisionLabel]
	if renamedMetrics := metricRenameAndLabel(rm, specialConversions); renamedMetrics != nil && !skipConversions {
		rawMetrics = renamedMetrics
	}

	for _, rawMetric := range rawMetrics {
		metric, err := rawToPrometheusMetric(rawMetric)
		if err != nil {
			invalidMetric := prometheus.NewInvalidMetric(prometheus.NewInvalidDesc(err), err)
			metrics = append(metrics, invalidMetric)
			continue
		}

		metrics = append(metrics, metric)
		if compatibleMode && !skipConversions {
			metrics = appendCompatibleMetric(metrics, rawMetric)
		}
	}

	return metrics
}

// histogramBoundKeys are the fields a histogram bucket uses to name the latency range it
// counts. Server status reports "lowerBound"; the opLatencies histograms added in MongoDB
// 8.3 report "micros". The key becomes the label that separates one bucket from the next,
// named after the field rather than normalised, since the two are not documented as
// meaning the same thing.
var histogramBoundKeys = []string{"lowerBound", "micros"}

// histogramBound returns the field a bucket is keyed by, and its value.
func histogramBound(bucket map[string]any) (string, any, bool) {
	for _, key := range histogramBoundKeys {
		if value, ok := bucket[key]; ok {
			return key, value, true
		}
	}

	return "", nil, false
}

func processHistogramSlice(prefix string, v []any, commonLabels map[string]string, compatibleMode bool) []prometheus.Metric {
	metrics := make([]prometheus.Metric, 0, len(v))
	for _, item := range v {
		bucket, ok := asMetricMap(item)
		if !ok {
			continue
		}

		boundKey, bound, ok := histogramBound(bucket)
		if !ok {
			continue
		}

		labels := make(map[string]string, len(commonLabels)+1)
		for name, value := range commonLabels {
			labels[name] = value
		}

		// Without a label naming the bucket, every bucket of the histogram produces the
		// same series and the registry rejects all but the first.
		labels[boundLabel(boundKey)] = fmt.Sprint(bound)
		metrics = appendMetricValue(metrics, prefix+".", "count", bucket["count"], labels, compatibleMode)
	}

	return metrics
}

// boundLabel is the label name for a bucket keyed by boundKey.
func boundLabel(boundKey string) string {
	if boundKey == "lowerBound" {
		return "lower_bound"
	}

	return boundKey
}

func isHistogramBucketSlice(prefix string, v []any) bool {
	if len(v) == 0 {
		return false
	}
	if !isHistogramPath(prefix) {
		return false
	}

	for _, item := range v {
		bucket, ok := asMetricMap(item)
		if !ok {
			return false
		}
		if _, _, ok := histogramBound(bucket); !ok {
			return false
		}
		if _, ok := bucket["count"]; !ok {
			return false
		}
	}

	return true
}

// isHistogramPath reports whether prefix names a histogram subtree. Server status uses
// "histograms", the opLatencies histograms added in MongoDB 8.3 use "histogram", and the
// queue wait time histograms added in MongoDB 9.0 are the "queueWaitTimeMicros" arrays
// themselves.
func isHistogramPath(prefix string) bool {
	for _, name := range []string{"histograms", "histogram", "queueWaitTimeMicros"} {
		if prefix == name || strings.Contains(prefix, "."+name+".") || strings.HasSuffix(prefix, "."+name) {
			return true
		}
	}

	return false
}

func asMetricMap(item any) (map[string]any, bool) {
	switch value := item.(type) {
	case map[string]any:
		return value, true
	case primitive.M:
		return map[string]any(value), true
	default:
		return nil, false
	}
}

type conversion struct {
	newName               string
	oldName               string
	labelConversions      map[string]string // key: current label, value: old exporter (compatible) label
	labelValueConversions map[string]string // key: current label, value: old exporter (compatible) label
	prefix                string
	suffixLabel           string
	suffixMapping         map[string]string
}

func metricRenameAndLabel(rm *rawMetric, convs []conversion) []*rawMetric {
	// check if the metric exists in the conversions array.
	// if it exists, it should be converted.
	var result []*rawMetric
	for _, cm := range convs {
		switch {
		case cm.newName != "" && rm.fqName == cm.newName: // first renaming case. See (1)
			result = append(result, newToOldMetric(rm, cm))

		case cm.prefix != "" && strings.HasPrefix(rm.fqName, cm.prefix): // second renaming case. See (2)
			conversionSuffix := strings.TrimPrefix(rm.fqName, cm.prefix)
			conversionSuffix = strings.TrimPrefix(conversionSuffix, "_")

			// Check that also the suffix matches.
			// In the conversion array, there are metrics with the same prefix but the 'old' name varies
			// also depending on the metic suffix
			if _, ok := cm.suffixMapping[conversionSuffix]; ok {
				om := createOldMetricFromNew(rm, cm)
				result = append(result, om)
			}
		}
	}

	return result
}

// specialConversions returns a list of special conversions we want to implement.
// See: https://jira.percona.com/browse/PMM-6506
var specialConversions = []conversion{ //nolint:gochecknoglobals
	{
		oldName:     "mongodb_ss_opLatencies_ops",
		prefix:      "mongodb_ss_opLatencies",
		suffixLabel: "op_type",
		suffixMapping: map[string]string{
			"commands_ops":     "commands",
			"reads_ops":        "reads",
			"transactions_ops": "transactions",
			"writes_ops":       "writes",
		},
	},
	{
		oldName:     "mongodb_ss_opLatencies_latency",
		prefix:      "mongodb_ss_opLatencies",
		suffixLabel: "op_type",
		suffixMapping: map[string]string{
			"commands_latency":     "commands",
			"reads_latency":        "reads",
			"transactions_latency": "transactions",
			"writes_latency":       "writes",
		},
	},
	// mongodb_ss_wt_concurrentTransactions_read_out
	// mongodb_ss_wt_concurrentTransactions_write_out
	{
		oldName:     "mongodb_ss_wt_concurrentTransactions_out",
		prefix:      "mongodb_ss_wt_concurrentTransactions",
		suffixLabel: "txn_rw",
		suffixMapping: map[string]string{
			"read_out":  "read",
			"write_out": "write",
		},
	},
	// mongodb_ss_wt_concurrentTransactions_read_available
	// mongodb_ss_wt_concurrentTransactions_write_available
	{
		oldName:     "mongodb_ss_wt_concurrentTransactions_available",
		prefix:      "mongodb_ss_wt_concurrentTransactions",
		suffixLabel: "txn_rw",
		suffixMapping: map[string]string{
			"read_available":  "read",
			"write_available": "write",
		},
	},
	// mongodb_ss_wt_concurrentTransactions_read_totalTickets
	// mongodb_ss_wt_concurrentTransactions_write_totalTickets
	{
		oldName:     "mongodb_ss_wt_concurrentTransactions_totalTickets",
		prefix:      "mongodb_ss_wt_concurrentTransactions",
		suffixLabel: "txn_rw",
		suffixMapping: map[string]string{
			"read_totalTickets":  "read",
			"write_totalTickets": "write",
		},
	},
}

// isWiredTigerLSMStat reports whether a bson key corresponds to a
// WiredTiger LSM-tree stat. MongoDB never uses LSM (it hardcodes
// type=file B-Tree), so the counters WiredTiger exposes under LSM are
// always zero in any deployment and just waste per-target series
// budget. The patterns cover both shapes the walker can see:
//
//   - the "LSM" sub-map itself inside storageStats.wiredTiger,
//     storageStats.indexDetails.<index>, oplog stats, etc; skipping
//     at this node drops the whole subtree in one go.
//   - leaf keys that already got flattened into "LSM_..." form before
//     we got here (e.g. LSM_bloom_filter_hits).
//   - the one serverStatus counter whose name embeds "lsm_manager"
//     (connection_close_yielded_for_lsm_manager_shutdown).
//
// See percona/mongodb_exporter#1247.
func isWiredTigerLSMStat(name string) bool {
	lowerName := strings.ToLower(name)

	return name == "LSM" ||
		strings.HasPrefix(name, "LSM_") ||
		strings.Contains(lowerName, "lsm_manager") ||
		strings.Contains(lowerName, "lsm manager")
}
