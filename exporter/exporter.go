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

// Package exporter implements the collectors and metrics handlers.
package exporter

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	_ "net/http/pprof"
	"strconv"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/prometheus/common/promslog"
	"go.mongodb.org/mongo-driver/mongo"

	"github.com/percona/mongodb_exporter/exporter/dsn_fix"
)

// Exporter holds Exporter methods and attributes.
type Exporter struct {
	client                *mongo.Client
	clientMu              sync.Mutex
	logger                *slog.Logger
	opts                  *Opts
	lock                  *sync.Mutex
	totalCollectionsCount int
}

// Opts holds new exporter options.
type Opts struct {
	CompatibleMode         bool
	DirectConnect          bool
	ConnectTimeoutMS       int
	DisableDefaultRegistry bool
	DiscoveringMode        bool
	GlobalConnPool         bool
	TimeoutOffset          int

	CollectAll                     bool
	EnableDBStats                  bool
	EnableDBStatsFreeStorage       bool
	EnableDiagnosticData           bool
	EnableDiagnosticDataHistograms bool
	EnableReplicasetStatus         bool
	EnableReplicasetConfig         bool
	EnableCurrentopMetrics         bool
	EnableTopMetrics               bool
	EnableIndexStats               bool
	EnableCollStats                bool
	EnableProfile                  bool
	EnableShards                   bool
	EnableFCV                      bool // Feature Compatibility Version.
	EnablePBMMetrics               bool

	EnableOverrideDescendingIndex bool

	// Only get stats for the collections matching this list of namespaces.
	// Example: db1.col1,db.col1
	CollStatsNamespaces    []string
	CollStatsLimit         int
	CollStatsEnableDetails bool
	IndexStatsCollections  []string
	CurrentOpSlowTime      string
	ProfileTimeTS          int

	Logger *slog.Logger

	URI      string
	NodeName string
}

var (
	errCannotHandleType   = errors.New("don't know how to handle data type")
	errUnexpectedDataType = errors.New("unexpected data type")
)

const (
	defaultCacheSize = 1000
)

// New connects to the database and returns a new Exporter instance.
func New(opts *Opts) *Exporter {
	if opts == nil {
		opts = new(Opts)
	}

	if opts.Logger == nil {
		promslogConfig := &promslog.Config{}
		opts.Logger = promslog.New(promslogConfig)
	}

	// Resolve CollectAll here, before the first scrape copies the options into the per-request options.
	if opts.CollectAll {
		if len(opts.CollStatsNamespaces) == 0 {
			opts.DiscoveringMode = true
		}
		opts.EnableDiagnosticData = true
		opts.EnableDBStats = true
		opts.EnableDBStatsFreeStorage = true
		opts.EnableCollStats = true
		opts.EnableTopMetrics = true
		opts.EnableReplicasetStatus = true
		opts.EnableReplicasetConfig = true
		opts.EnableIndexStats = true
		opts.EnableCurrentopMetrics = true
		opts.EnableProfile = true
		opts.EnableShards = true
		opts.EnableFCV = true
		opts.EnablePBMMetrics = true
	}

	ctx := context.Background()

	exp := &Exporter{
		logger:                opts.Logger,
		opts:                  opts,
		lock:                  &sync.Mutex{},
		totalCollectionsCount: -1, // Not calculated yet. waiting the db connection.
	}
	// Try initial connect. Connection will be retried with every scrape.
	go func() {
		_, err := exp.getClient(ctx)
		if err != nil {
			exp.logger.Error("Cannot connect to MongoDB", "error", err)
		}
	}()

	return exp
}

func (e *Exporter) getTotalCollectionsCount() int {
	e.lock.Lock()
	defer e.lock.Unlock()

	return e.totalCollectionsCount
}

func (e *Exporter) makeRegistry(ctx context.Context, client *mongo.Client, topologyInfo labelsGetter, requestOpts Opts) *prometheus.Registry {
	registry := prometheus.NewRegistry()

	nodeType, err := getNodeType(ctx, client)
	if err != nil {
		e.logger.Error("Registry - Cannot get node type", "error", err)
	}

	dbBuildInfo, err := retrieveMongoDBBuildInfo(ctx, client, e.logger.With("component", "buildInfo"))
	if err != nil {
		// Since MongoDB 8.1 buildInfo requires authentication, which arbiters can't provide.
		if nodeType == typeArbiter {
			e.logger.Debug("Registry - Cannot get MongoDB buildInfo", "error", err)
		} else {
			e.logger.Warn("Registry - Cannot get MongoDB buildInfo", "error", err)
		}
	}

	gc := newGeneralCollector(ctx, client, nodeType, e.opts.Logger)
	registry.MustRegister(gc)

	// Enable collectors like collstats and indexstats depending on the number of collections
	// present in the database.
	limitsOk := e.opts.CollStatsLimit <= 0 || // Unlimited
		e.getTotalCollectionsCount() <= e.opts.CollStatsLimit

	// Work on a copy: the per-node changes below must not leak into e.opts, which every scrape reads.
	opts := *e.opts

	// arbiter only have isMaster privileges
	if nodeType == typeArbiter {
		opts.EnableDBStats = false
		opts.EnableDBStatsFreeStorage = false
		opts.EnableCollStats = false
		opts.EnableTopMetrics = false
		opts.EnableReplicasetStatus = false
		opts.EnableIndexStats = false
		opts.EnableCurrentopMetrics = false
		opts.EnableProfile = false
		opts.EnableShards = false
		opts.EnableFCV = false
		opts.EnablePBMMetrics = false
	}

	// If we manually set the collection names we want or auto discovery is set.
	if (len(opts.CollStatsNamespaces) > 0 || opts.DiscoveringMode) && opts.EnableCollStats && limitsOk && requestOpts.EnableCollStats {
		cc := newCollectionStatsCollector(ctx, client, opts.Logger,
			opts.DiscoveringMode,
			topologyInfo, opts.CollStatsNamespaces, opts.CollStatsEnableDetails)
		registry.MustRegister(cc)
	}

	// If we manually set the collection names we want or auto discovery is set.
	if (len(opts.IndexStatsCollections) > 0 || opts.DiscoveringMode) && opts.EnableIndexStats && limitsOk && requestOpts.EnableIndexStats {
		ic := newIndexStatsCollector(ctx, client, opts.Logger,
			opts.DiscoveringMode, opts.EnableOverrideDescendingIndex,
			topologyInfo, opts.IndexStatsCollections)
		registry.MustRegister(ic)
	}

	if opts.EnableDiagnosticData && requestOpts.EnableDiagnosticData {
		ddc := newDiagnosticDataCollector(ctx, client, opts.Logger,
			opts.CompatibleMode, topologyInfo, dbBuildInfo, opts.EnableDiagnosticDataHistograms)
		registry.MustRegister(ddc)
	}

	if opts.EnableDBStats && limitsOk && requestOpts.EnableDBStats {
		cc := newDBStatsCollector(ctx, client, opts.Logger,
			opts.CompatibleMode, topologyInfo, nil, opts.EnableDBStatsFreeStorage)
		registry.MustRegister(cc)
	}

	if opts.EnableCurrentopMetrics && nodeType != typeMongos && requestOpts.EnableCurrentopMetrics {
		coc := newCurrentopCollector(ctx, client, opts.Logger,
			opts.CompatibleMode, topologyInfo, opts.CurrentOpSlowTime)
		registry.MustRegister(coc)
	}

	if opts.EnableProfile && nodeType != typeMongos && limitsOk && requestOpts.EnableProfile && opts.ProfileTimeTS != 0 {
		pc := newProfileCollector(ctx, client, opts.Logger,
			opts.CompatibleMode, topologyInfo, opts.ProfileTimeTS)
		registry.MustRegister(pc)
	}

	if opts.EnableTopMetrics && nodeType != typeMongos && limitsOk && requestOpts.EnableTopMetrics {
		tc := newTopCollector(ctx, client, opts.Logger, topologyInfo)
		registry.MustRegister(tc)
	}

	// replSetGetStatus is not supported through mongos.
	if opts.EnableReplicasetStatus && nodeType != typeMongos && requestOpts.EnableReplicasetStatus {
		rsgsc := newReplicationSetStatusCollector(ctx, client, opts.Logger,
			opts.CompatibleMode, topologyInfo)
		registry.MustRegister(rsgsc)
	}

	// replSetGetStatus is not supported through mongos.
	if opts.EnableReplicasetConfig && nodeType != typeMongos && requestOpts.EnableReplicasetConfig {
		rsgsc := newReplicationSetConfigCollector(ctx, client, opts.Logger,
			opts.CompatibleMode, topologyInfo)
		registry.MustRegister(rsgsc)
	}
	if opts.EnableShards && nodeType == typeMongos && requestOpts.EnableShards {
		sc := newShardsCollector(ctx, client, opts.Logger, opts.CompatibleMode)
		registry.MustRegister(sc)
	}

	if opts.EnableFCV && nodeType != typeMongos {
		fcvc := newFeatureCompatibilityCollector(ctx, client, opts.Logger)
		registry.MustRegister(fcvc)
	}

	if opts.EnablePBMMetrics && requestOpts.EnablePBMMetrics {
		pbmc := newPbmCollector(ctx, client, opts.URI, opts.ConnectTimeoutMS, opts.Logger)
		registry.MustRegister(pbmc)
	}

	return registry
}

func (e *Exporter) getClient(ctx context.Context) (*mongo.Client, error) {
	if e.opts.GlobalConnPool {
		// Get global client. Maybe it must be initialized first.
		// Initialization is retried with every scrape until it succeeds once.
		e.clientMu.Lock()
		defer e.clientMu.Unlock()

		// If client is already initialized, and Ping is successful -- return it.
		if e.client != nil {
			err := e.client.Ping(ctx, nil)
			if err != nil {
				return nil, fmt.Errorf("cannot connect to MongoDB: %w", err)
			}

			return e.client, nil
		}

		client, err := connect(context.Background(), e.opts)
		if err != nil {
			return nil, err
		}
		e.client = client

		return client, nil
	}

	// !e.opts.GlobalConnPool: create new client for every scrape.
	client, err := connect(ctx, e.opts)
	if err != nil {
		return nil, err
	}

	return client, nil
}

// Handler returns an http.Handler that serves metrics. Can be used instead of
// run for hooking up custom HTTP servers.
func (e *Exporter) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		scrapeTimeoutHeader := r.Header.Get("X-Prometheus-Scrape-Timeout-Seconds")
		seconds := 10.0

		if scrapeTimeoutHeader != "" {
			if parsedSeconds, err := strconv.ParseFloat(scrapeTimeoutHeader, 64); err == nil {
				seconds = parsedSeconds
			} else {
				e.logger.Info("Invalid X-Prometheus-Scrape-Timeout-Seconds header", "error", err)
			}
		}
		seconds -= float64(e.opts.TimeoutOffset)

		var client *mongo.Client
		ctx, cancel := context.WithTimeout(r.Context(), time.Duration(seconds*float64(time.Second)))
		defer cancel()

		requestOpts := GetRequestOpts(r.URL.Query()["collect[]"], e.opts)

		client, err := e.getClient(ctx)
		if err != nil {
			e.logger.Error("Cannot connect to MongoDB", "error", err)
		}

		if client != nil && e.getTotalCollectionsCount() <= 0 {
			count, err := nonSystemCollectionsCount(ctx, client, nil, nil)
			if err == nil {
				e.lock.Lock()
				e.totalCollectionsCount = count
				e.lock.Unlock()
			}
		}

		// Close client after usage.
		if !e.opts.GlobalConnPool {
			defer func() {
				if client != nil {
					err := client.Disconnect(ctx)
					if err != nil {
						e.logger.Error("Cannot disconnect client", "error", err)
					}
				}
			}()
		}

		var gatherers prometheus.Gatherers

		if !e.opts.DisableDefaultRegistry {
			gatherers = append(gatherers, prometheus.DefaultGatherer)
		}

		var registry *prometheus.Registry
		var ti *topologyInfo
		if client != nil {
			// Topology can change between requests, so we need to get it every time.
			ti = newTopologyInfo(ctx, client, e.logger)
			registry = e.makeRegistry(ctx, client, ti, requestOpts)
		} else {
			registry = prometheus.NewRegistry()
			gc := newGeneralCollector(ctx, client, "", e.opts.Logger)
			registry.MustRegister(gc)
		}

		gatherers = append(gatherers, registry)

		// Delegate http serving to Prometheus client library, which will call collector.Collect.
		h := promhttp.HandlerFor(gatherers, promhttp.HandlerOpts{
			ErrorHandling: promhttp.ContinueOnError,
			ErrorLog:      newHTTPErrorLogger(e.logger),
		})

		h.ServeHTTP(w, r)
	})
}

// GetRequestOpts makes exporter.Opts structure from request filters and default options.
func GetRequestOpts(filters []string, defaultOpts *Opts) Opts {
	requestOpts := Opts{}

	if len(filters) == 0 {
		requestOpts = *defaultOpts
	}

	for _, filter := range filters {
		switch filter {
		case "diagnosticdata":
			requestOpts.EnableDiagnosticData = true
		case "replicasetstatus":
			requestOpts.EnableReplicasetStatus = true
		case "replicasetconfig":
			requestOpts.EnableReplicasetConfig = true
		case "dbstats":
			requestOpts.EnableDBStats = true
		case "topmetrics":
			requestOpts.EnableTopMetrics = true
		case "currentopmetrics":
			requestOpts.EnableCurrentopMetrics = true
		case "indexstats":
			requestOpts.EnableIndexStats = true
		case "collstats":
			requestOpts.EnableCollStats = true
		case "profile":
			requestOpts.EnableProfile = true
		case "shards":
			requestOpts.EnableShards = true
		case "fcv":
			requestOpts.EnableFCV = true
		case "pbm":
			requestOpts.EnablePBMMetrics = true
		}
	}

	return requestOpts
}

func connect(ctx context.Context, opts *Opts) (*mongo.Client, error) {
	clientOpts, err := dsn_fix.ClientOptionsForDSN(opts.URI)
	if err != nil {
		return nil, fmt.Errorf("invalid dsn: %w", err)
	}

	clientOpts.SetDirect(opts.DirectConnect)
	clientOpts.SetAppName("mongodb_exporter")

	if clientOpts.ConnectTimeout == nil {
		connectTimeout := time.Duration(opts.ConnectTimeoutMS) * time.Millisecond
		clientOpts.SetConnectTimeout(connectTimeout)
		clientOpts.SetServerSelectionTimeout(connectTimeout)
	}

	client, err := mongo.Connect(ctx, clientOpts)
	if err != nil {
		return nil, fmt.Errorf("invalid MongoDB options: %w", err)
	}

	err = client.Ping(ctx, nil)
	if err != nil {
		// Ping failed. Close background connections. Error is ignored since the ping error is more relevant.
		_ = client.Disconnect(ctx)

		return nil, fmt.Errorf("cannot connect to MongoDB: %w", err)
	}

	return client, nil
}
