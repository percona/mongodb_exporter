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
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/prometheus/common/promslog"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
	"go.mongodb.org/mongo-driver/mongo/readpref"
	"golang.org/x/sync/singleflight"

	"github.com/percona/mongodb_exporter/exporter/dsn_fix"
)

// Exporter holds Exporter methods and attributes.
type Exporter struct {
	// client is the pooled client, nil until a connect has succeeded.
	client atomic.Pointer[pooledClient]
	// clientGroup collapses concurrent attempts to build client into one connect.
	clientGroup           singleflight.Group
	logger                *slog.Logger
	opts                  *Opts
	lock                  *sync.Mutex
	totalCollectionsCount int
	// nodeType is the last node type a lookup returned. Guarded by lock.
	nodeType     mongoDBNodeType
	awsIRSA      *awsIRSAProvider
	connectFn    func(context.Context, *options.ClientOptions) (*mongo.Client, error)
	disconnectFn func(context.Context, *mongo.Client) error
}

// pooledClient is the cached client with its health state: a generation, bumped by each passing
// check, packed into one word with the failures since, so a stale failure cannot count.
type pooledClient struct {
	*mongo.Client

	health         atomic.Uint64
	credsExpiresAt time.Time
	mu             sync.Mutex
	refs           int
	retired        bool
	disconnectOnce sync.Once
	disconnectFn   func(context.Context, *mongo.Client) error
}

// tryAcquire borrows p if it has not been retired yet.
func (p *pooledClient) tryAcquire() bool {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.retired {
		return false
	}

	p.refs++

	return true
}

// release returns an active borrow and disconnects p once retired and drained.
func (p *pooledClient) release(logger *slog.Logger) {
	p.mu.Lock()
	p.refs--
	shouldDisconnect := p.refs == 0 && p.retired
	p.mu.Unlock()

	if shouldDisconnect {
		p.disconnectAsync(logger)
	}
}

// retire marks p ineligible for new borrows and disconnects it once active borrows drain.
func (p *pooledClient) retire(logger *slog.Logger) {
	p.mu.Lock()
	p.retired = true
	shouldDisconnect := p.refs == 0
	p.mu.Unlock()

	if shouldDisconnect {
		p.disconnectAsync(logger)
	}
}

func (p *pooledClient) disconnectAsync(logger *slog.Logger) {
	p.disconnectOnce.Do(func() {
		if p.Client == nil {
			return
		}

		fn := p.disconnectFn
		if fn == nil {
			fn = disconnectClient
		}

		go func() {
			err := fn(context.Background(), p.Client)
			if err != nil && logger != nil {
				logger.Debug("Retired MongoDB client did not disconnect cleanly", "error", err)
			}
		}()
	})
}

// generation returns the current health-check generation; failures from older ones are stale.
func (p *pooledClient) generation() uint64 {
	return p.health.Load() >> healthGenerationShift
}

// pass records a passing check. It returns false once a failing check has claimed the eviction,
// since the pending disconnect would break this scrape.
func (p *pooledClient) pass() bool {
	for {
		current := p.health.Load()
		if current&healthFailureMask >= maxConsecutivePingFailures {
			return false
		}

		next := (current>>healthGenerationShift + 1) << healthGenerationShift
		if p.health.CompareAndSwap(current, next) {
			return true
		}
	}
}

// fail records a failed check from generation gen; only the first failure per generation counts.
// It returns true for exactly one check: the one that reaches maxConsecutivePingFailures.
func (p *pooledClient) fail(gen uint64) bool {
	for {
		current := p.health.Load()
		if current>>healthGenerationShift != gen {
			return false
		}

		failures := current&healthFailureMask + 1
		if p.health.CompareAndSwap(current, (gen+1)<<healthGenerationShift|failures) {
			return failures == maxConsecutivePingFailures
		}
	}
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
	errConnectPanicked    = errors.New("cannot connect to MongoDB: connect panicked")
	errClientEvicted      = errors.New("cannot connect to MongoDB: pooled client is being replaced")
)

const (
	defaultCacheSize = 1000

	// defaultConnectTimeout replaces a zero (unbounded) timeout where one is required.
	// It matches the driver's server-selection default.
	defaultConnectTimeout = 30 * time.Second

	// defaultMaxConnIdleTime closes idle connections, which the driver otherwise reuses unchecked
	// even after a middlebox has dropped them.
	defaultMaxConnIdleTime = 5 * time.Minute

	// maxConsecutivePingFailures is how many failed health checks in a row evict the pooled client.
	maxConsecutivePingFailures = 3

	// disconnectTimeout bounds a teardown disconnect, whose endSessions can otherwise wait forever
	// on a vanished server.
	disconnectTimeout = 5 * time.Second

	// healthGenerationShift splits pooledClient.health into generation (high) and failures (low).
	healthGenerationShift = 32
	healthFailureMask     = 1<<healthGenerationShift - 1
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

	exp := &Exporter{
		logger:                opts.Logger,
		opts:                  opts,
		lock:                  &sync.Mutex{},
		totalCollectionsCount: -1, // Not calculated yet. waiting the db connection.
		awsIRSA:               newAWSIRSAProvider(),
	}
	// Warm the pool so the first scrape does not pay for the connect. Scrapes retry on failure,
	// but log it here so a bad URI surfaces at startup.
	if opts.GlobalConnPool {
		go func() {
			_, release, err := exp.acquireClient(context.Background())
			release()
			if err != nil {
				exp.logger.Error("Cannot connect to MongoDB", "error", err)
			}
		}()
	}

	return exp
}

func (e *Exporter) getTotalCollectionsCount() int {
	e.lock.Lock()
	defer e.lock.Unlock()

	return e.totalCollectionsCount
}

func (e *Exporter) makeRegistry(ctx context.Context, client *mongo.Client, topologyInfo labelsGetter, requestOpts Opts) *prometheus.Registry {
	registry := prometheus.NewRegistry()

	nodeType, err := e.nodeTypeFor(ctx, client)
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

	if e.opts.CollectAll {
		if len(e.opts.CollStatsNamespaces) == 0 {
			e.opts.DiscoveringMode = true
		}
		e.opts.EnableDiagnosticData = true
		e.opts.EnableDBStats = true
		e.opts.EnableDBStatsFreeStorage = true
		e.opts.EnableCollStats = true
		e.opts.EnableTopMetrics = true
		e.opts.EnableReplicasetStatus = true
		e.opts.EnableReplicasetConfig = true
		e.opts.EnableIndexStats = true
		e.opts.EnableCurrentopMetrics = true
		e.opts.EnableProfile = true
		e.opts.EnableShards = true
		e.opts.EnableFCV = true
		e.opts.EnablePBMMetrics = true
	}

	// arbiter only have isMaster privileges
	if nodeType == typeArbiter {
		e.opts.EnableDBStats = false
		e.opts.EnableDBStatsFreeStorage = false
		e.opts.EnableCollStats = false
		e.opts.EnableTopMetrics = false
		e.opts.EnableReplicasetStatus = false
		e.opts.EnableIndexStats = false
		e.opts.EnableCurrentopMetrics = false
		e.opts.EnableProfile = false
		e.opts.EnableShards = false
		e.opts.EnableFCV = false
		e.opts.EnablePBMMetrics = false
	}

	// If we manually set the collection names we want or auto discovery is set.
	if (len(e.opts.CollStatsNamespaces) > 0 || e.opts.DiscoveringMode) && e.opts.EnableCollStats && limitsOk && requestOpts.EnableCollStats {
		cc := newCollectionStatsCollector(ctx, client, e.opts.Logger,
			e.opts.DiscoveringMode,
			topologyInfo, e.opts.CollStatsNamespaces, e.opts.CollStatsEnableDetails)
		registry.MustRegister(cc)
	}

	// If we manually set the collection names we want or auto discovery is set.
	if (len(e.opts.IndexStatsCollections) > 0 || e.opts.DiscoveringMode) && e.opts.EnableIndexStats && limitsOk && requestOpts.EnableIndexStats {
		ic := newIndexStatsCollector(ctx, client, e.opts.Logger,
			e.opts.DiscoveringMode, e.opts.EnableOverrideDescendingIndex,
			topologyInfo, e.opts.IndexStatsCollections)
		registry.MustRegister(ic)
	}

	if e.opts.EnableDiagnosticData && requestOpts.EnableDiagnosticData {
		ddc := newDiagnosticDataCollector(ctx, client, e.opts.Logger,
			e.opts.CompatibleMode, topologyInfo, dbBuildInfo, e.opts.EnableDiagnosticDataHistograms)
		registry.MustRegister(ddc)
	}

	if e.opts.EnableDBStats && limitsOk && requestOpts.EnableDBStats {
		cc := newDBStatsCollector(ctx, client, e.opts.Logger,
			e.opts.CompatibleMode, topologyInfo, nil, e.opts.EnableDBStatsFreeStorage)
		registry.MustRegister(cc)
	}

	if e.opts.EnableCurrentopMetrics && nodeType != typeMongos && requestOpts.EnableCurrentopMetrics {
		coc := newCurrentopCollector(ctx, client, e.opts.Logger,
			e.opts.CompatibleMode, topologyInfo, e.opts.CurrentOpSlowTime)
		registry.MustRegister(coc)
	}

	if e.opts.EnableProfile && nodeType != typeMongos && limitsOk && requestOpts.EnableProfile && e.opts.ProfileTimeTS != 0 {
		pc := newProfileCollector(ctx, client, e.opts.Logger,
			e.opts.CompatibleMode, topologyInfo, e.opts.ProfileTimeTS)
		registry.MustRegister(pc)
	}

	if e.opts.EnableTopMetrics && nodeType != typeMongos && limitsOk && requestOpts.EnableTopMetrics {
		tc := newTopCollector(ctx, client, e.opts.Logger, topologyInfo)
		registry.MustRegister(tc)
	}

	// replSetGetStatus is not supported through mongos.
	if e.opts.EnableReplicasetStatus && nodeType != typeMongos && requestOpts.EnableReplicasetStatus {
		rsgsc := newReplicationSetStatusCollector(ctx, client, e.opts.Logger,
			e.opts.CompatibleMode, topologyInfo)
		registry.MustRegister(rsgsc)
	}

	// replSetGetStatus is not supported through mongos.
	if e.opts.EnableReplicasetConfig && nodeType != typeMongos && requestOpts.EnableReplicasetConfig {
		rsgsc := newReplicationSetConfigCollector(ctx, client, e.opts.Logger,
			e.opts.CompatibleMode, topologyInfo)
		registry.MustRegister(rsgsc)
	}
	if e.opts.EnableShards && nodeType == typeMongos && requestOpts.EnableShards {
		sc := newShardsCollector(ctx, client, e.opts.Logger, e.opts.CompatibleMode)
		registry.MustRegister(sc)
	}

	if e.opts.EnableFCV && nodeType != typeMongos {
		fcvc := newFeatureCompatibilityCollector(ctx, client, e.opts.Logger)
		registry.MustRegister(fcvc)
	}

	if e.opts.EnablePBMMetrics && requestOpts.EnablePBMMetrics {
		pbmc := newPbmCollector(ctx, client, e.opts.URI, e.opts.ConnectTimeoutMS, e.opts.Logger)
		registry.MustRegister(pbmc)
	}

	return registry
}

func noopRelease() {}

// getClient returns a client to scrape with, always within the scrape's budget, so a struggling
// MongoDB shows up as mongodb_up 0 rather than a timed-out scrape.
func (e *Exporter) getClient(ctx context.Context) (*mongo.Client, error) {
	client, release, err := e.acquireClient(ctx)
	release()

	return client, err
}

func (e *Exporter) acquireClient(ctx context.Context) (*mongo.Client, func(), error) {
	if !e.opts.GlobalConnPool {
		// Create a new client for every scrape. The caller disconnects it.
		client, err := connectWithProvider(ctx, e.opts, e.awsIRSA)

		return client, noopRelease, err
	}

	if client, release, handled, err := e.acquirePooledClient(ctx); handled {
		return client, release, err
	}

	return e.buildAndAcquireClient(ctx)
}

func (e *Exporter) acquirePooledClient(ctx context.Context) (*mongo.Client, func(), bool, error) {
	pooled := e.client.Load()
	if pooled == nil {
		return nil, noopRelease, false, nil
	}

	if e.awsIRSA != nil && e.awsIRSA.isExpired(pooled.credsExpiresAt) {
		e.dropClient(pooled, errAWSCredentialsExpired)

		return nil, noopRelease, false, nil
	}

	if !pooled.tryAcquire() {
		return nil, noopRelease, false, nil
	}

	if e.awsIRSA != nil && e.awsIRSA.isExpiring(pooled.credsExpiresAt) {
		go e.refreshPooledClient(pooled)
	}

	client, err := e.checkClient(ctx, pooled)
	if err != nil {
		pooled.release(e.logger)

		return nil, noopRelease, true, err
	}

	return client, func() { pooled.release(e.logger) }, true, nil
}

func (e *Exporter) buildAndAcquireClient(ctx context.Context) (*mongo.Client, func(), error) {
	// The connect has its own budget, so scrapes shorter than a connect can still fill the pool.
	// Concurrent scrapes share one connect, each giving up at its own deadline.
	built := e.clientGroup.DoChan("", e.buildClient)

	select {
	case res := <-built:
		if res.Err != nil {
			return nil, noopRelease, res.Err
		}

		// select may pick this case even though ctx is done. Fail the spent scrape anyway;
		// the client is cached for the next one.
		if ctx.Err() != nil {
			return nil, noopRelease, fmt.Errorf("cannot connect to MongoDB: %w", ctx.Err())
		}

		pooled := res.Val.(*pooledClient) //nolint:forcetypeassert
		if !pooled.tryAcquire() {
			return nil, noopRelease, errClientEvicted
		}

		return pooled.Client, func() { pooled.release(e.logger) }, nil
	case <-ctx.Done():
		return nil, noopRelease, fmt.Errorf("cannot connect to MongoDB: %w", ctx.Err())
	}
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

		client, releaseClient, err := e.acquireClient(ctx)
		defer releaseClient()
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

		// Close client after usage, in the background since it can take up to disconnectTimeout.
		if !e.opts.GlobalConnPool {
			defer func() {
				if client != nil {
					go func() {
						err := disconnectClient(ctx, client)
						if err != nil {
							e.logger.Error("Cannot disconnect client", "error", err)
						}
					}()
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

// nodeTypeFor returns the node type, falling back to the last known one if the lookup fails,
// so a spent scrape does not relabel mongodb_up and leave a stale series.
func (e *Exporter) nodeTypeFor(ctx context.Context, client *mongo.Client) (mongoDBNodeType, error) {
	nodeType, err := getNodeType(ctx, client)

	e.lock.Lock()
	defer e.lock.Unlock()

	if err != nil {
		return e.nodeType, err
	}

	e.nodeType = nodeType

	return nodeType, nil
}

// checkClient pings the pooled client, returning it if healthy and dropping it after repeated failures.
func (e *Exporter) checkClient(ctx context.Context, pooled *pooledClient) (*mongo.Client, error) {
	// A check that never ran must not count toward eviction, or a few spent scrapes would evict
	// a healthy client. A ping that times out once started does count.
	if ctx.Err() != nil {
		return nil, fmt.Errorf("cannot connect to MongoDB: %w", ctx.Err())
	}

	gen := pooled.generation()

	// PrimaryPreferred, as for mongodb_up: the default primary read preference fails during an
	// election and would evict a healthy client.
	err := pooled.Ping(ctx, readpref.PrimaryPreferred())
	if err == nil {
		if !pooled.pass() {
			// A failing check has claimed eviction and is about to disconnect this client.
			return nil, errClientEvicted
		}

		return pooled.Client, nil
	}

	// A disconnected client is dropped at once; other failures evict once they repeat. A cancelled
	// scrape (Prometheus hung up) says nothing about the client, so it does not count.
	cancelled := errors.Is(ctx.Err(), context.Canceled)

	if errors.Is(err, mongo.ErrClientDisconnected) || (!cancelled && pooled.fail(gen)) {
		e.dropClient(pooled, err)
	}

	return nil, fmt.Errorf("cannot connect to MongoDB: %w", err)
}

// dropClient removes pooled from the cache and retires it for background teardown.
// Only the caller that wins the swap initiates retirement.
func (e *Exporter) dropClient(pooled *pooledClient, cause error) {
	if !e.client.CompareAndSwap(pooled, nil) {
		return
	}

	e.logger.Warn("Dropping unusable MongoDB client, reconnecting on next scrape", "error", cause)
	pooled.retire(e.logger)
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

func (e *Exporter) dialMongo(ctx context.Context, clientOpts *options.ClientOptions) (*mongo.Client, error) {
	if e.connectFn != nil {
		return e.connectFn(ctx, clientOpts)
	}

	return connectWith(ctx, clientOpts)
}

// refreshPooledClient builds and pings a replacement pooled client before swapping out old,
// leaving old cached and usable if credential resolution or connect fails.
func (e *Exporter) refreshPooledClient(old *pooledClient) {
	if e.client.Load() != old {
		return
	}

	_, _, _ = e.clientGroup.Do("", e.buildClient)
}

func (e *Exporter) swapPooledClient(prev, next *pooledClient) (*pooledClient, error) {
	if prev != nil && e.client.CompareAndSwap(prev, next) {
		prev.retire(e.logger)

		return next, nil
	}

	if e.client.CompareAndSwap(nil, next) {
		return next, nil
	}

	next.retire(e.logger)

	if current := e.client.Load(); current != nil {
		return current, nil
	}

	return nil, errClientEvicted
}

// buildClient connects and caches the pooled client. It runs as a singleflight flight.
func (e *Exporter) buildClient() (_ any, err error) {
	// singleflight re-panics on a goroutine nothing recovers, which would crash the process.
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("%w: %v", errConnectPanicked, r)
		}
	}()

	// A flight started after an earlier one finished must not replace the live client.
	prev := e.client.Load()
	if prev != nil && (e.awsIRSA == nil || !e.awsIRSA.isExpiring(prev.credsExpiresAt)) {
		return prev, nil
	}

	// Resolved inside the flight: mongodb+srv:// lookups take no context and would block a scrape.
	clientOpts, err := clientOptionsFor(e.opts)
	if err != nil {
		return nil, err
	}

	connectCtx, cancel := context.WithTimeout(context.Background(), boundConnect(clientOpts))
	defer cancel()

	expiresAt, err := e.awsIRSA.applyCredentials(connectCtx, clientOpts)
	if err != nil {
		e.logger.Error("AWS IRSA STS credential resolution failed", "error", err)

		return nil, err
	}

	newClient, err := e.dialMongo(connectCtx, clientOpts)
	if err != nil {
		// Waiting scrapes may have given up already, so log the cause here.
		e.logger.Error("MongoDB connect attempt failed", "error", err)

		return nil, err
	}

	return e.swapPooledClient(prev, &pooledClient{
		Client:         newClient,
		credsExpiresAt: expiresAt,
		disconnectFn:   e.disconnectFn,
	})
}

// clientOptionsFor builds driver options. URI timeouts win over --mongodb.connect-timeout-ms, and
// a URI connectTimeoutMS alone keeps the default selection timeout. Zero means unbounded.
func clientOptionsFor(opts *Opts) (*options.ClientOptions, error) {
	clientOpts, err := dsn_fix.ClientOptionsForDSN(opts.URI)
	if err != nil {
		return nil, fmt.Errorf("invalid dsn: %w", err)
	}

	clientOpts.SetDirect(opts.DirectConnect)
	clientOpts.SetAppName("mongodb_exporter")

	if clientOpts.MaxConnIdleTime == nil {
		clientOpts.SetMaxConnIdleTime(defaultMaxConnIdleTime)
	}

	var connectTimeout time.Duration
	if opts.ConnectTimeoutMS > 0 {
		connectTimeout = time.Duration(opts.ConnectTimeoutMS) * time.Millisecond
	}

	connectFromURI := clientOpts.ConnectTimeout != nil
	if connectFromURI {
		connectTimeout = *clientOpts.ConnectTimeout
	}

	selectionTimeout := connectTimeout
	switch {
	case clientOpts.ServerSelectionTimeout != nil:
		selectionTimeout = *clientOpts.ServerSelectionTimeout
	case connectFromURI:
		selectionTimeout = defaultConnectTimeout
	}

	clientOpts.SetConnectTimeout(connectTimeout)
	clientOpts.SetServerSelectionTimeout(selectionTimeout)

	return clientOpts, nil
}

// boundConnect replaces zero timeouts for the detached pooled connect and returns its budget:
// the sum of both timeouts, since the driver spends them in sequence.
func boundConnect(clientOpts *options.ClientOptions) time.Duration {
	connectTimeout := defaultConnectTimeout
	if clientOpts.ConnectTimeout != nil && *clientOpts.ConnectTimeout > 0 {
		connectTimeout = *clientOpts.ConnectTimeout
	}

	selectionTimeout := defaultConnectTimeout
	if clientOpts.ServerSelectionTimeout != nil && *clientOpts.ServerSelectionTimeout > 0 {
		selectionTimeout = *clientOpts.ServerSelectionTimeout
	}

	clientOpts.SetConnectTimeout(connectTimeout)
	clientOpts.SetServerSelectionTimeout(selectionTimeout)

	return connectTimeout + selectionTimeout
}

// disconnectClient disconnects on a cancel-only context: a deadline makes the driver busy-wait
// for checked-out connections, while cancellation still bounds endSessions.
func disconnectClient(ctx context.Context, client *mongo.Client) error {
	ctx, cancel := disconnectContext(ctx)
	defer cancel()

	return client.Disconnect(ctx) //nolint:wrapcheck
}

// disconnectContext returns a context detached from ctx's cancellation, with no deadline,
// that is cancelled after disconnectTimeout.
func disconnectContext(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	timer := time.AfterFunc(disconnectTimeout, cancel)

	return ctx, func() {
		timer.Stop()
		cancel()
	}
}

func connect(ctx context.Context, opts *Opts) (*mongo.Client, error) {
	return connectWithProvider(ctx, opts, nil)
}

func connectWithProvider(ctx context.Context, opts *Opts, awsIRSA *awsIRSAProvider) (*mongo.Client, error) {
	clientOpts, err := clientOptionsFor(opts)
	if err != nil {
		return nil, err
	}

	if _, err = awsIRSA.applyCredentials(ctx, clientOpts); err != nil {
		return nil, err
	}

	return connectWith(ctx, clientOpts)
}

// connectWith is connect for a caller that already holds resolved options.
func connectWith(ctx context.Context, clientOpts *options.ClientOptions) (*mongo.Client, error) {
	client, err := mongo.Connect(ctx, clientOpts)
	if err != nil {
		return nil, fmt.Errorf("invalid MongoDB options: %w", err)
	}

	// PrimaryPreferred so a replica set mid-election still connects.
	err = client.Ping(ctx, readpref.PrimaryPreferred())
	if err != nil {
		// Ping failed. Close background connections asynchronously; the ping error is more relevant.
		go func() { _ = disconnectClient(ctx, client) }()

		return nil, fmt.Errorf("cannot connect to MongoDB: %w", err)
	}

	return client, nil
}
