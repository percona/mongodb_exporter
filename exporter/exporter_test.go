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
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/promslog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/integration/mtest"
	"go.mongodb.org/mongo-driver/mongo/options"

	"github.com/percona/mongodb_exporter/internal/tu"
)

const (
	// minTestShards is the number of shards a cluster needs before a test can
	// observe metrics coming from more than one of them.
	minTestShards = 2
	// shardedTestDocs is large enough that every shard of the test cluster ends up
	// owning documents of the collection.
	shardedTestDocs = 100
)

// Use this for testing because labels like cluster ID are not constant in docker containers
// so we cannot use the real topology labels in tests.
type labelsGetterMock struct{}

func (l labelsGetterMock) baseLabels() map[string]string {
	return map[string]string{}
}

func (l labelsGetterMock) loadLabels(context.Context) error {
	return nil
}

// metricLabels flattens the label pairs of a gathered metric into a map.
func metricLabels(m *dto.Metric) map[string]string {
	labels := make(map[string]string, len(m.GetLabel()))
	for _, label := range m.GetLabel() {
		labels[label.GetName()] = label.GetValue()
	}

	return labels
}

// shardTestCollection shards dbName.collName over every shard of the test cluster
// reached through mongos, so that $collStats and $indexStats report one document
// per shard. It skips the test only when the cluster itself cannot exercise
// sharding, meaning it has fewer than two shards.
func shardTestCollection(ctx context.Context, t *testing.T, client *mongo.Client, dbName, collName string) {
	t.Helper()

	admin := client.Database("admin")

	var shardList struct {
		Shards []bson.M `bson:"shards"`
	}
	require.NoError(t, admin.RunCommand(ctx, bson.D{{Key: "listShards", Value: 1}}).Decode(&shardList))

	if len(shardList.Shards) < minTestShards {
		t.Skipf("the test cluster has %d shards, at least %d are needed", len(shardList.Shards), minTestShards)
	}

	require.NoError(t, admin.RunCommand(ctx, bson.D{{Key: "enableSharding", Value: dbName}}).Err())

	// A hashed shard key on an empty collection presplits the initial chunks and
	// spreads them over all shards, so every shard owns chunks of the collection.
	shardCmd := bson.D{
		{Key: "shardCollection", Value: dbName + "." + collName},
		{Key: "key", Value: bson.D{{Key: "_id", Value: "hashed"}}},
	}
	require.NoError(t, admin.RunCommand(ctx, shardCmd).Err())
}

// gatherShardedMetrics shards dbName.collName over the test cluster, fills it with documents so
// that every shard reports on it, and returns what c exposes for it. The collector is expected
// to be scoped to that one namespace.
func gatherShardedMetrics(ctx context.Context, t *testing.T, client *mongo.Client,
	dbName, collName string, c prometheus.Collector,
) []*dto.MetricFamily {
	t.Helper()

	shardTestCollection(ctx, t, client, dbName, collName)

	docs := make([]any, 0, shardedTestDocs)
	for i := range shardedTestDocs {
		docs = append(docs, bson.M{"f1": i})
	}
	_, err := client.Database(dbName).Collection(collName).InsertMany(ctx, docs)
	require.NoError(t, err)

	// Register runs Describe, which collects everything, and rejects a metric name described
	// with two different label sets. That is how a shard label set for only some of the
	// documents would surface.
	registry := prometheus.NewPedanticRegistry()
	require.NoError(t, registry.Register(c))

	families, err := registry.Gather()
	require.NoError(t, err)

	return families
}

// shardedSeriesLabels returns the labels of every series of dbName.collName exposed by the metric
// families whose name starts with namePrefix, asserting that each of them carries a shard.
func shardedSeriesLabels(t *testing.T, families []*dto.MetricFamily,
	namePrefix, dbName, collName string,
) []map[string]string {
	t.Helper()

	var series []map[string]string
	for _, family := range families {
		if !strings.HasPrefix(family.GetName(), namePrefix) {
			continue
		}
		for _, metric := range family.GetMetric() {
			labels := metricLabels(metric)
			if labels["database"] != dbName || labels["collection"] != collName {
				continue
			}

			require.NotEmpty(t, labels["shard"], "series without a shard label: %s %v", family.GetName(), labels)
			series = append(series, labels)
		}
	}

	require.NotEmpty(t, series, "no %s* series for %s.%s", namePrefix, dbName, collName)

	return series
}

//nolint:funlen
func TestConnect(t *testing.T) {
	hostname := "127.0.0.1"
	ctx := context.Background()

	ports := map[string]string{
		"standalone":          tu.GetenvDefault("TEST_MONGODB_STANDALONE_PORT", "27017"),
		"shard-1 primary":     tu.GetenvDefault("TEST_MONGODB_S1_PRIMARY_PORT", "17001"),
		"shard-1 secondary-1": tu.GetenvDefault("TEST_MONGODB_S1_SECONDARY1_PORT", "17002"),
		"shard-1 secondary-2": tu.GetenvDefault("TEST_MONGODB_S1_SECONDARY2_PORT", "17003"),
		"shard-2 primary":     tu.GetenvDefault("TEST_MONGODB_S2_PRIMARY_PORT", "17004"),
		"shard-2 secondary-1": tu.GetenvDefault("TEST_MONGODB_S2_SECONDARY1_PORT", "17005"),
		"shard-2 secondary-2": tu.GetenvDefault("TEST_MONGODB_S2_SECONDARY2_PORT", "17006"),
		"config server 1":     tu.GetenvDefault("TEST_MONGODB_CONFIGSVR1_PORT", "17007"),
		"mongos":              tu.GetenvDefault("TEST_MONGODB_MONGOS_PORT", "17000"),
	}

	t.Run("Connect without SSL", func(t *testing.T) {
		for name, port := range ports {
			exporterOpts := &Opts{
				URI:           fmt.Sprintf("mongodb://%s/admin", net.JoinHostPort(hostname, port)),
				DirectConnect: true,
			}
			client, err := connect(ctx, exporterOpts)
			assert.NoError(t, err, name)
			err = client.Disconnect(ctx)
			assert.NoError(t, err, name)
		}
	})

	//nolint:dupl
	t.Run("Test per-request connection", func(t *testing.T) {
		log := promslog.New(&promslog.Config{})

		exporterOpts := &Opts{
			Logger:         log,
			URI:            fmt.Sprintf("mongodb://127.0.0.1:%s/admin", tu.MongoDBS1PrimaryPort),
			GlobalConnPool: false,
			DirectConnect:  true,
		}

		e := New(exporterOpts)

		ts := httptest.NewServer(e.Handler())
		defer ts.Close()

		var wg sync.WaitGroup
		for i := 0; i < 10; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				res, err := http.Get(ts.URL) //nolint:noctx
				assert.Nil(t, cachedClient(e))
				assert.NoError(t, err)
				g, err := io.ReadAll(res.Body)
				_ = res.Body.Close()
				assert.NoError(t, err)
				assert.NotEmpty(t, g)
			}()
		}

		wg.Wait()
	})

	//nolint:dupl
	t.Run("Test global connection", func(t *testing.T) {
		log := promslog.New(&promslog.Config{})

		exporterOpts := &Opts{
			Logger:         log,
			URI:            fmt.Sprintf("mongodb://127.0.0.1:%s/admin", tu.MongoDBS1PrimaryPort),
			GlobalConnPool: true,
			DirectConnect:  true,
		}

		e := New(exporterOpts)

		ts := httptest.NewServer(e.Handler())
		defer ts.Close()

		var wg sync.WaitGroup
		for i := 0; i < 10; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				res, err := http.Get(ts.URL) //nolint:noctx
				assert.NotNil(t, cachedClient(e))
				assert.NoError(t, err)
				g, err := io.ReadAll(res.Body)
				_ = res.Body.Close()
				assert.NoError(t, err)
				assert.NotEmpty(t, g)
			}()
		}

		wg.Wait()
	})
}

// newPooledExporter builds a pooled exporter, skipping New's background connect.
func newPooledExporter(t *testing.T) *Exporter {
	t.Helper()

	log := promslog.New(&promslog.Config{})

	opts := &Opts{
		Logger:         log,
		URI:            fmt.Sprintf("mongodb://127.0.0.1:%s/admin", tu.MongoDBS1PrimaryPort),
		GlobalConnPool: true,
		DirectConnect:  true,
	}

	return &Exporter{
		logger:                log,
		opts:                  opts,
		lock:                  &sync.Mutex{},
		totalCollectionsCount: -1,
	}
}

// cachedClient returns the pooled client, or nil if none has been built yet.
func cachedClient(e *Exporter) *mongo.Client {
	if pooled := e.client.Load(); pooled != nil {
		return pooled.Client
	}

	return nil
}

// blackHoleMongo listens but never answers, so a handshake hangs until timeout. It returns the
// address, a channel closed on the first accept, and the accept count.
func blackHoleMongo(t *testing.T) (string, <-chan struct{}, *atomic.Int32) {
	t.Helper()

	var listenCfg net.ListenConfig
	listener, err := listenCfg.Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })

	dialed := make(chan struct{})
	var accepts atomic.Int32
	go func() {
		// Keep accepted conns referenced so a GC finalizer cannot close them into a reset.
		var conns []net.Conn
		defer func() {
			for _, conn := range conns {
				_ = conn.Close()
			}
		}()

		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			conns = append(conns, conn)
			if accepts.Add(1) == 1 {
				close(dialed)
			}
		}
	}()

	return listener.Addr().String(), dialed, &accepts
}

// stallingMongo proxies TCP to a live mongod and can withhold replies, keeping an operation's
// connection checked out.
type stallingMongo struct {
	listener net.Listener
	upstream string

	mu      sync.Mutex
	stalled bool
	waiters []chan struct{}
	conns   []net.Conn
}

func newStallingMongo(t *testing.T, upstream string) *stallingMongo {
	t.Helper()

	var listenCfg net.ListenConfig
	listener, err := listenCfg.Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)

	proxy := &stallingMongo{listener: listener, upstream: upstream}
	go proxy.serve()

	t.Cleanup(func() {
		_ = listener.Close()
		proxy.mu.Lock()
		defer proxy.mu.Unlock()

		for _, conn := range proxy.conns {
			_ = conn.Close()
		}
	})

	return proxy
}

func (p *stallingMongo) addr() string {
	return p.listener.Addr().String()
}

// stall stops forwarding; the returned channel closes once a message is actually withheld.
func (p *stallingMongo) stall() <-chan struct{} {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.stalled = true
	waiter := make(chan struct{})
	p.waiters = append(p.waiters, waiter)

	return waiter
}

func (p *stallingMongo) serve() {
	for {
		down, err := p.listener.Accept()
		if err != nil {
			return
		}

		p.mu.Lock()
		p.conns = append(p.conns, down)
		p.mu.Unlock()

		var dialer net.Dialer
		up, err := dialer.DialContext(context.Background(), "tcp", p.upstream)
		if err != nil {
			_ = down.Close()

			continue
		}

		p.mu.Lock()
		p.conns = append(p.conns, up)
		p.mu.Unlock()

		go p.pipe(up, down)
		go p.pipe(down, up)
	}
}

func (p *stallingMongo) pipe(dst, src net.Conn) {
	buf := make([]byte, 32*1024)

	for {
		n, err := src.Read(buf)
		if n > 0 {
			p.gate()

			_, writeErr := dst.Write(buf[:n])
			if writeErr != nil {
				return
			}
		}

		if err != nil {
			return
		}
	}
}

// gate blocks while the proxy is stalled, first waking stall's waiters.
func (p *stallingMongo) gate() {
	p.mu.Lock()
	stalled := p.stalled
	for _, waiter := range p.waiters {
		close(waiter)
	}
	p.waiters = nil
	p.mu.Unlock()

	for stalled {
		time.Sleep(10 * time.Millisecond)

		p.mu.Lock()
		stalled = p.stalled
		p.mu.Unlock()
	}
}

// syncBuffer collects log output written from a flight's goroutine while the test reads it.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	// bytes.Buffer.Write documents that its error is always nil.
	n, _ := b.buf.Write(p)

	return n, nil
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.String()
}

// A client failing repeated health checks is dropped so the next scrape builds a new one,
// but a single failure is not enough.
func TestGlobalConnPoolDropsClientAfterRepeatedPingFailures(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	e := newPooledExporter(t)
	addr, _, _ := blackHoleMongo(t)
	e.opts.URI = "mongodb://" + addr + "/admin"
	e.opts.ConnectTimeoutMS = 200

	// An unreachable server fails with a selection error, exercising the counter rather than
	// the disconnected fast path.
	clientOpts, err := clientOptionsFor(e.opts)
	require.NoError(t, err)
	unreachable, err := mongo.Connect(ctx, clientOpts)
	require.NoError(t, err)
	e.client.Store(&pooledClient{Client: unreachable})

	for range maxConsecutivePingFailures - 1 {
		_, err = e.getClient(ctx)
		require.Error(t, err)
		require.Same(t, unreachable, cachedClient(e), "client was dropped before the failures added up")
	}

	_, err = e.getClient(ctx)
	require.Error(t, err)
	require.Nil(t, cachedClient(e), "failing client stayed cached")

	// The disconnect runs in the background but must still happen, or the topology leaks.
	require.Eventually(t, func() bool {
		return errors.Is(unreachable.Ping(ctx, nil), mongo.ErrClientDisconnected)
	}, 5*time.Second, 20*time.Millisecond, "the dropped client was never disconnected")
}

// Failures from checks that started before a passing one are stale and must not evict.
func TestPooledClientIgnoresHealthChecksOvertakenByAPass(t *testing.T) {
	t.Parallel()

	pooled := new(pooledClient)

	// Three checks start, then one that started later passes before any of them return.
	gen := pooled.generation()
	pooled.pass()

	for range maxConsecutivePingFailures {
		require.False(t, pooled.fail(gen), "a check the pass overtook counted towards eviction")
	}

	// Checks started after the pass still evict, one round at a time.
	for i := range maxConsecutivePingFailures {
		last := i == maxConsecutivePingFailures-1
		assert.Equal(t, last, pooled.fail(pooled.generation()), "failure %d of %d", i+1, maxConsecutivePingFailures)
	}

	// Once the eviction is claimed, a later pass cannot give the client back.
	require.False(t, pooled.pass(), "a pass resurrected a client already claimed for eviction")

	// And a pass in the middle of a run starts the count over.
	pooled = new(pooledClient)
	gen = pooled.generation()
	require.False(t, pooled.fail(gen), "one failure is not enough to evict")
	require.True(t, pooled.pass())

	for i := range maxConsecutivePingFailures {
		last := i == maxConsecutivePingFailures-1
		assert.Equal(t, last, pooled.fail(pooled.generation()), "the count did not start over after a pass")
	}
}

// A check that runs out of scrape budget still counts, or a wedged client stays cached whenever
// the budget is shorter than the driver's selection timeout.
func TestGlobalConnPoolDropsClientWhenScrapesOutrunTheDriverTimeout(t *testing.T) {
	t.Parallel()

	e := newPooledExporter(t)
	addr, _, _ := blackHoleMongo(t)
	e.opts.URI = "mongodb://" + addr + "/admin"
	// Selection outlasts every scrape below, so checks can only fail on the scrape deadline.
	e.opts.ConnectTimeoutMS = 30000

	clientOpts, err := clientOptionsFor(e.opts)
	require.NoError(t, err)
	unreachable, err := mongo.Connect(t.Context(), clientOpts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = unreachable.Disconnect(context.Background()) })
	e.client.Store(&pooledClient{Client: unreachable})

	for range maxConsecutivePingFailures {
		scrape, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		_, err = e.getClient(scrape)
		cancel()
		require.Error(t, err)
	}

	require.Nil(t, cachedClient(e), "a client that never answers inside the scrape budget stayed cached")
}

// A check cancelled because Prometheus hung up says nothing about the client and must not count.
func TestGlobalConnPoolIgnoresCancelledHealthChecks(t *testing.T) {
	t.Parallel()

	e := newPooledExporter(t)
	addr, _, _ := blackHoleMongo(t)
	e.opts.URI = "mongodb://" + addr + "/admin"
	// Long enough that nothing but the cancellation can end a ping.
	e.opts.ConnectTimeoutMS = 30000

	clientOpts, err := clientOptionsFor(e.opts)
	require.NoError(t, err)
	unreachable, err := mongo.Connect(t.Context(), clientOpts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = unreachable.Disconnect(context.Background()) })
	e.client.Store(&pooledClient{Client: unreachable})

	for range maxConsecutivePingFailures {
		ctx, cancel := context.WithCancel(t.Context())
		time.AfterFunc(50*time.Millisecond, cancel)

		_, err = e.getClient(ctx)
		cancel()
		require.Error(t, err)
	}

	require.Same(t, unreachable, cachedClient(e), "scrapes their caller hung up on evicted the client")
}

// A passing check resets the failure count, so only consecutive failures evict.
func TestGlobalConnPoolPassRetiresEarlierFailures(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	e := newPooledExporter(t)

	first, err := e.getClient(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = first.Disconnect(context.Background()) })

	pooled := e.client.Load()
	require.NotNil(t, pooled)

	// One short of the threshold, then a real health check passes through getClient.
	for range maxConsecutivePingFailures - 1 {
		require.False(t, pooled.fail(pooled.generation()))
	}
	before := pooled.generation()

	_, err = e.getClient(ctx)
	require.NoError(t, err)
	require.Greater(t, pooled.generation(), before, "a passing health check did not start a new generation")

	// So the count starts over, and the same number of failures no longer evicts.
	for range maxConsecutivePingFailures - 1 {
		require.False(t, pooled.fail(pooled.generation()))
	}
	require.NotNil(t, cachedClient(e), "failures a pass should have retired evicted the client")
}

// A scrape whose check passes after another check claimed the eviction must not get the client
// that is about to be disconnected.
func TestGlobalConnPoolPassDoesNotHandOutAClaimedClient(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	e := newPooledExporter(t)

	client, err := e.getClient(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Disconnect(context.Background()) })

	pooled := e.client.Load()
	require.NotNil(t, pooled)

	// A concurrent check claims the eviction but has not yet swapped the client out.
	for i := range maxConsecutivePingFailures {
		last := i == maxConsecutivePingFailures-1
		require.Equal(t, last, pooled.fail(pooled.generation()), "failure %d of %d", i+1, maxConsecutivePingFailures)
	}

	// This scrape's check passes but is refused anyway.
	_, err = e.getClient(ctx)
	require.ErrorIs(t, err, errClientEvicted)
	require.Same(t, client, cachedClient(e), "the passing check evicted the client itself")
}

// Many concurrent checks per round: -race catches non-atomic access, the totals catch lost updates.
func TestPooledClientHealthStateUnderConcurrency(t *testing.T) {
	t.Parallel()

	// Enough checks, released together, that a read-modify-write would lose some of them.
	const checksPerRound = 500

	pooled := new(pooledClient)

	var drops atomic.Int32

	// Each round's checks fail together and must count once.
	for range maxConsecutivePingFailures {
		gen := pooled.generation()

		var wg sync.WaitGroup
		start := make(chan struct{})

		for range checksPerRound {
			wg.Go(func() {
				<-start

				if pooled.fail(gen) {
					drops.Add(1)
				}
			})
		}
		close(start)
		wg.Wait()
	}

	// Exactly one check claims the eviction.
	assert.Equal(t, int32(1), drops.Load(), "the eviction was claimed more than once")

	// Exactly one failure counted per round.
	assert.Equal(t, uint64(maxConsecutivePingFailures), pooled.health.Load()&healthFailureMask,
		"a round did not count exactly one of its concurrent checks")
}

// The pooled client outlives the request that built it and is reused by the next scrape.
func TestGlobalConnPoolHandlerReusesOneLiveClient(t *testing.T) {
	t.Parallel()

	e := New(&Opts{
		Logger:         promslog.New(&promslog.Config{}),
		URI:            fmt.Sprintf("mongodb://127.0.0.1:%s/admin", tu.MongoDBS1PrimaryPort),
		GlobalConnPool: true,
		DirectConnect:  true,
	})

	ts := httptest.NewServer(e.Handler())
	t.Cleanup(ts.Close)

	scrape := func() {
		res, err := http.Get(ts.URL) //nolint:noctx
		require.NoError(t, err)
		body, err := io.ReadAll(res.Body)
		_ = res.Body.Close()
		require.NoError(t, err)
		require.Contains(t, string(body), `mongodb_up{cluster_role="mongod"} 1`)
	}

	scrape()
	first := cachedClient(e)
	require.NotNil(t, first, "the scrape did not leave a client in the pool")

	scrape()
	require.Same(t, first, cachedClient(e), "the second scrape replaced the pooled client")
	require.NoError(t, first.Ping(t.Context(), nil), "the pooled client was disconnected after the scrape")

	t.Cleanup(func() { _ = first.Disconnect(context.Background()) })
}

// A disconnected client never recovers, so it is dropped without waiting for the threshold.
func TestGlobalConnPoolDropsDisconnectedClientAtOnce(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	e := newPooledExporter(t)

	first, err := e.getClient(ctx)
	require.NoError(t, err)
	require.NoError(t, first.Disconnect(ctx))

	_, err = e.getClient(ctx)
	require.Error(t, err)
	require.Nil(t, cachedClient(e), "disconnected client stayed cached")

	second, err := e.getClient(ctx)
	require.NoError(t, err)
	assert.NotSame(t, first, second)
	assert.NoError(t, second.Ping(ctx, nil))

	require.NoError(t, second.Disconnect(ctx))
}

// The pooled client outlives the scrape that built it, since the driver does not retain the
// context passed to mongo.Connect.
func TestGlobalConnPoolClientOutlivesCreatingScrape(t *testing.T) {
	t.Parallel()

	e := newPooledExporter(t)

	scrape, cancel := context.WithCancel(t.Context())
	first, err := e.getClient(scrape)
	require.NoError(t, err)
	t.Cleanup(func() { _ = first.Disconnect(context.Background()) })

	// The scrape that created the client ends.
	cancel()

	second, err := e.getClient(t.Context())
	require.NoError(t, err)
	assert.Same(t, first, second, "pooled client was lost when its creating scrape ended")
	assert.NoError(t, second.Ping(t.Context(), nil))
}

// A scrape giving up must not cancel the connect, or a short budget would keep the pool empty.
func TestGlobalConnPoolCacheWarmsAfterScrapeGivesUp(t *testing.T) {
	t.Parallel()

	e := newPooledExporter(t)
	// Keep the flight's budget under the wait below, so no client lands after cleanup.
	e.opts.ConnectTimeoutMS = 5000
	t.Cleanup(func() {
		if client := cachedClient(e); client != nil {
			_ = client.Disconnect(context.Background())
		}
	})

	// No budget at all, so the scrape cannot wait for the connect it starts.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, err := e.getClient(ctx)
	require.Error(t, err)

	require.Eventually(t, func() bool {
		return cachedClient(e) != nil
	}, 15*time.Second, 50*time.Millisecond,
		"the connect was cancelled along with the scrape, leaving the pool empty")
}

// A scrape must not wait out a connect another caller started.
func TestGlobalConnPoolScrapeGivesUpOnConnectInFlight(t *testing.T) {
	t.Parallel()

	e := newPooledExporter(t)
	addr, dialed, accepts := blackHoleMongo(t)
	e.opts.URI = "mongodb://" + addr + "/admin"
	e.opts.ConnectTimeoutMS = 3000

	inFlight := make(chan struct{})
	go func() {
		defer close(inFlight)
		_, _ = e.getClient(context.Background())
	}()

	// Wait for the accept so the scrape below joins an in-flight connect.
	select {
	case <-dialed:
	case <-time.After(10 * time.Second):
		t.Fatal("the background connect never dialled")
	}

	budget := 300 * time.Millisecond
	ctx, cancel := context.WithTimeout(t.Context(), budget)
	defer cancel()

	start := time.Now()
	_, err := e.getClient(ctx)
	elapsed := time.Since(start)

	require.Error(t, err)

	// Bounded by the flight's budget rather than the scrape's, to tolerate slow runners.
	flightBudget := 2 * time.Duration(e.opts.ConnectTimeoutMS) * time.Millisecond
	assert.Less(t, elapsed, flightBudget/2,
		"scrape waited for the in-flight connect instead of giving up on its budget")

	// Well past the flight's budget of connect plus selection timeout.
	select {
	case <-inFlight:
	case <-time.After(10 * time.Second):
		t.Fatal("the background connect never returned")
	}

	// A few redials are normal; many mean the fixture dropped the socket and the driver saw resets.
	assert.Less(t, accepts.Load(), int32(6), "the black hole did not hold the connection open")
}

// A failed flight logs its cause, since the scrapes that started it only saw their deadline.
func TestGlobalConnPoolLogsConnectFailureAfterScrapesGaveUp(t *testing.T) {
	t.Parallel()

	var logs syncBuffer
	e := newPooledExporter(t)
	e.logger = slog.New(slog.NewTextHandler(&logs, nil))
	addr, _, _ := blackHoleMongo(t)
	e.opts.URI = "mongodb://" + addr + "/admin"
	e.opts.ConnectTimeoutMS = 1000

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, err := e.getClient(ctx)
	require.ErrorIs(t, err, context.Canceled)

	require.Eventually(t, func() bool {
		return strings.Contains(logs.String(), "MongoDB connect attempt failed")
	}, 5*time.Second, 50*time.Millisecond, "the flight's failure was never logged")
	assert.Contains(t, logs.String(), "server selection error", "the log carries the cause, not just a deadline")
}

// A connect panic must come back as an error, since singleflight re-panics where nothing recovers.
func TestGlobalConnPoolBuildTurnsPanicIntoError(t *testing.T) {
	t.Parallel()

	// Nil options are the cheapest panic to hand the flight.
	e := &Exporter{logger: promslog.New(&promslog.Config{})}

	res := <-e.clientGroup.DoChan("", e.buildClient)
	require.ErrorIs(t, res.Err, errConnectPanicked)
}

// New warms the pool only when pooling; otherwise every scrape builds its own client.
func TestNewConnectsAtStartupOnlyForPool(t *testing.T) {
	t.Parallel()

	for name, pool := range map[string]bool{"pool on": true, "pool off": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			addr, dialed, _ := blackHoleMongo(t)
			New(&Opts{
				Logger:           promslog.New(&promslog.Config{}),
				URI:              "mongodb://" + addr + "/admin",
				GlobalConnPool:   pool,
				DirectConnect:    true,
				ConnectTimeoutMS: 1000,
			})

			select {
			case <-dialed:
				assert.True(t, pool, "startup connected although every scrape builds its own client")
			case <-time.After(2 * time.Second):
				assert.False(t, pool, "the pool was not warmed at startup")
			}
		})
	}
}

// Expired scrapes must not evict a healthy client, however many expire together.
func TestGlobalConnPoolKeepsClientOnTransientError(t *testing.T) {
	t.Parallel()

	e := newPooledExporter(t)

	first, err := e.getClient(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { _ = first.Disconnect(context.Background()) })

	for range maxConsecutivePingFailures + 1 {
		expired, cancel := context.WithCancel(t.Context())
		cancel()

		_, err = e.getClient(expired)
		require.Error(t, err)
		require.Same(t, first, cachedClient(e), "healthy client was dropped after a scrape ran out of time")
	}

	assert.NoError(t, first.Ping(t.Context(), nil), "the client the scrapes gave up on is still usable")
}

// How this test works?
// When connected to a MongoS instance, the makeRegistry method should skip
// adding replSetGetStatusCollector. To test that, we try to unregister a
// replSetGetStatusCollector and it should return false since it wasn't registered.
// Note: Two Collectors are considered equal if their Describe method yields the
// same set of descriptors.
// unregister will try to Describe to get the descriptors set, and we are using
// DescribeByCollect so, in the logs, you will see an error:
// msg="cannot get replSetGetStatus: replSetGetStatus is not supported through mongos"
// This is correct. Collect is being executed to Describe and Unregister.
func TestMongoS(t *testing.T) {
	hostname := "127.0.0.1"
	ctx := context.Background()

	tests := []struct {
		port string
		want bool
	}{
		{
			port: tu.GetenvDefault("TEST_MONGODB_MONGOS_PORT", "17000"),
			want: false,
		},
		{
			port: tu.GetenvDefault("TEST_MONGODB_S1_PRIMARY_PORT", "17001"),
			want: true,
		},
	}

	for _, test := range tests {
		exporterOpts := &Opts{
			Logger:                 promslog.New(&promslog.Config{}),
			URI:                    fmt.Sprintf("mongodb://%s/admin", net.JoinHostPort(hostname, test.port)),
			DirectConnect:          true,
			GlobalConnPool:         false,
			EnableReplicasetStatus: true,
		}

		client, err := connect(ctx, exporterOpts)
		assert.NoError(t, err)

		e := New(exporterOpts)
		rsgsc := newReplicationSetStatusCollector(ctx, client, e.opts.Logger, e.opts.CompatibleMode, new(labelsGetterMock))

		r := e.makeRegistry(ctx, client, new(labelsGetterMock), *e.opts)

		res := r.Unregister(rsgsc)
		assert.Equal(t, test.want, res, fmt.Sprintf("Port: %v", test.port))
		err = client.Disconnect(ctx)
		assert.NoError(t, err)
	}
}

func TestMongoUpMetric(t *testing.T) {
	ctx := context.Background()

	type testcase struct {
		URI         string
		clusterRole string
		Want        int
	}

	testCases := []testcase{
		{URI: "mongodb://127.0.0.1:12345/admin", Want: 0},
		{URI: fmt.Sprintf("mongodb://127.0.0.1:%s/admin", tu.GetenvDefault("TEST_MONGODB_STANDALONE_PORT", "27017")), Want: 1, clusterRole: "mongod"},
		{URI: fmt.Sprintf("mongodb://127.0.0.1:%s/admin", tu.GetenvDefault("TEST_MONGODB_S1_PRIMARY_PORT", "17001")), Want: 1, clusterRole: "mongod"},
		{URI: fmt.Sprintf("mongodb://127.0.0.1:%s/admin", tu.GetenvDefault("TEST_MONGODB_S1_SECONDARY1_PORT", "17002")), Want: 1, clusterRole: "mongod"},
		{URI: fmt.Sprintf("mongodb://127.0.0.1:%s/admin", tu.GetenvDefault("TEST_MONGODB_S1_ARBITER_PORT", "17011")), Want: 1, clusterRole: "arbiter"},
		{URI: fmt.Sprintf("mongodb://127.0.0.1:%s/admin", tu.GetenvDefault("TEST_MONGODB_MONGOS_PORT", "17000")), Want: 1, clusterRole: "mongos"},
	}

	for _, tc := range testCases {
		t.Run(tc.clusterRole+"/"+tc.URI, func(t *testing.T) {
			exporterOpts := &Opts{
				Logger:           promslog.New(&promslog.Config{}),
				URI:              tc.URI,
				ConnectTimeoutMS: 200,
				DirectConnect:    true,
				GlobalConnPool:   false,
				CollectAll:       true,
			}

			client, err := connect(ctx, exporterOpts)
			if tc.Want == 1 {
				assert.NoError(t, err, "Must be able to connect to %s", tc.URI)
			} else {
				assert.Error(t, err, "Must be unable to connect to %s", tc.URI)
			}

			e := New(exporterOpts)
			nodeType, _ := getNodeType(ctx, client)
			gc := newGeneralCollector(ctx, client, nodeType, e.opts.Logger)
			r := e.makeRegistry(ctx, client, new(labelsGetterMock), *e.opts)

			expected := strings.NewReader(fmt.Sprintf(`
		# HELP mongodb_up Whether MongoDB is up.
		# TYPE mongodb_up gauge
		mongodb_up {cluster_role="%s"} %s`, tc.clusterRole, strconv.Itoa(tc.Want)) + "\n")

			filter := []string{
				"mongodb_up",
			}
			err = testutil.CollectAndCompare(gc, expected, filter...)
			assert.NoError(t, err, "mongodb_up metric should be %d", tc.Want)

			res := r.Unregister(gc)
			assert.Equal(t, true, res)
		})
	}
}

// Driver timeouts and the caller's connect deadline must agree, or a shorter outer deadline
// aborts every handshake.
//
//nolint:funlen
func TestClientOptionsForResolvesTimeoutsForBothPaths(t *testing.T) {
	t.Parallel()

	const uri = "mongodb://127.0.0.1:27017/admin"

	tests := map[string]struct {
		uri              string
		connectTimeoutMS int
		// Per-scrape client: the scrape's context bounds it, so zero stays unbounded.
		wantConnect   time.Duration
		wantSelection time.Duration
		// Detached pooled connect: zero is replaced by the default.
		wantBoundedConnect   time.Duration
		wantBoundedSelection time.Duration
		wantBudget           time.Duration
	}{
		// connectTimeoutMS alone leaves selection at the driver default.
		"connect timeout in the uri keeps the default selection window": {
			uri:                  uri + "?connectTimeoutMS=8000",
			connectTimeoutMS:     5000,
			wantConnect:          8 * time.Second,
			wantSelection:        defaultConnectTimeout,
			wantBoundedConnect:   8 * time.Second,
			wantBoundedSelection: defaultConnectTimeout,
			wantBudget:           8*time.Second + defaultConnectTimeout,
		},
		// A zero from the URI means no timeout; only the pooled connect replaces it.
		"zero connect timeout in the uri is kept per scrape and bounded for the pool": {
			uri:                  uri + "?connectTimeoutMS=0",
			connectTimeoutMS:     5000,
			wantConnect:          0,
			wantSelection:        defaultConnectTimeout,
			wantBoundedConnect:   defaultConnectTimeout,
			wantBoundedSelection: defaultConnectTimeout,
			wantBudget:           2 * defaultConnectTimeout,
		},
		"flag applies when the uri is silent": {
			uri:                  uri,
			connectTimeoutMS:     5000,
			wantConnect:          5 * time.Second,
			wantSelection:        5 * time.Second,
			wantBoundedConnect:   5 * time.Second,
			wantBoundedSelection: 5 * time.Second,
			wantBudget:           10 * time.Second,
		},
		"explicit selection timeout in the uri is left alone": {
			uri:                  uri + "?connectTimeoutMS=8000&serverSelectionTimeoutMS=2000",
			connectTimeoutMS:     5000,
			wantConnect:          8 * time.Second,
			wantSelection:        2 * time.Second,
			wantBoundedConnect:   8 * time.Second,
			wantBoundedSelection: 2 * time.Second,
			wantBudget:           10 * time.Second,
		},
		// The budget must include the selection timeout, not just the connect timeout.
		"selection timeout longer than connect widens the budget": {
			uri:                  uri + "?connectTimeoutMS=2000&serverSelectionTimeoutMS=8000",
			connectTimeoutMS:     5000,
			wantConnect:          2 * time.Second,
			wantSelection:        8 * time.Second,
			wantBoundedConnect:   2 * time.Second,
			wantBoundedSelection: 8 * time.Second,
			wantBudget:           10 * time.Second,
		},
		"selection timeout alone widens the budget past the flag": {
			uri:                  uri + "?serverSelectionTimeoutMS=8000",
			connectTimeoutMS:     5000,
			wantConnect:          5 * time.Second,
			wantSelection:        8 * time.Second,
			wantBoundedConnect:   5 * time.Second,
			wantBoundedSelection: 8 * time.Second,
			wantBudget:           13 * time.Second,
		},
		// Zero stays unbounded per scrape; the pooled connect falls back to the default.
		"zero selection timeout in the uri is kept per scrape and bounded for the pool": {
			uri:                  uri + "?connectTimeoutMS=5000&serverSelectionTimeoutMS=0",
			connectTimeoutMS:     5000,
			wantConnect:          5 * time.Second,
			wantSelection:        0,
			wantBoundedConnect:   5 * time.Second,
			wantBoundedSelection: defaultConnectTimeout,
			wantBudget:           5*time.Second + defaultConnectTimeout,
		},
		"nothing set leaves the scrape in charge and falls back for the pool": {
			uri:                  uri,
			connectTimeoutMS:     0,
			wantConnect:          0,
			wantSelection:        0,
			wantBoundedConnect:   defaultConnectTimeout,
			wantBoundedSelection: defaultConnectTimeout,
			wantBudget:           2 * defaultConnectTimeout,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			clientOpts, err := clientOptionsFor(&Opts{URI: test.uri, ConnectTimeoutMS: test.connectTimeoutMS})
			require.NoError(t, err)

			require.NotNil(t, clientOpts.ConnectTimeout)
			assert.Equal(t, test.wantConnect, *clientOpts.ConnectTimeout,
				"connect timeout a per-scrape client is given")
			require.NotNil(t, clientOpts.ServerSelectionTimeout,
				"unset would leave the driver to decide, and the budget could not follow it")
			assert.Equal(t, test.wantSelection, *clientOpts.ServerSelectionTimeout,
				"selection timeout a per-scrape client is given")

			budget := boundConnect(clientOpts)
			assert.Equal(t, test.wantBoundedConnect, *clientOpts.ConnectTimeout,
				"connect timeout the detached pooled connect is given")
			assert.Equal(t, test.wantBoundedSelection, *clientOpts.ServerSelectionTimeout,
				"selection timeout the detached pooled connect is given")
			assert.Equal(t, test.wantBudget, budget, "budget a caller would bound the attempt with")
		})
	}
}

// Idle connections are pruned, since the driver otherwise reuses them unchecked.
func TestClientOptionsForPrunesIdleConnections(t *testing.T) {
	t.Parallel()

	const uri = "mongodb://127.0.0.1:27017/admin"

	clientOpts, err := clientOptionsFor(&Opts{URI: uri})
	require.NoError(t, err)
	require.NotNil(t, clientOpts.MaxConnIdleTime, "idle connections would never be pruned")
	assert.Equal(t, 5*time.Minute, *clientOpts.MaxConnIdleTime)

	clientOpts, err = clientOptionsFor(&Opts{URI: uri + "?maxIdleTimeMS=1000"})
	require.NoError(t, err)
	require.NotNil(t, clientOpts.MaxConnIdleTime)
	assert.Equal(t, time.Second, *clientOpts.MaxConnIdleTime, "the uri's own setting was overridden")
}

// A flight started after an earlier one finished must return the cached client rather than
// connect again and strand it.
func TestGlobalConnPoolBuildDoesNotOrphanCachedClient(t *testing.T) {
	t.Parallel()

	e := newPooledExporter(t)

	first, err := e.getClient(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { _ = first.Disconnect(context.Background()) })

	// Exactly what that second flight runs.
	got, err := e.buildClient()
	require.NoError(t, err)

	assert.Same(t, first, got, "the flight connected again instead of taking the cached client")
	assert.Same(t, first, cachedClient(e), "the cached client was displaced, and nothing disconnects it")
}

// The teardown context must be cancellable but carry no deadline, which would make the driver
// busy-wait. Asserted on the context, since an end-to-end check races session expiry.
func TestDisconnectContextIsCancelledAndCarriesNoDeadline(t *testing.T) {
	t.Parallel()

	scrape, endScrape := context.WithCancel(t.Context())
	ctx, cancel := disconnectContext(scrape)
	defer cancel()

	_, hasDeadline := ctx.Deadline()
	require.False(t, hasDeadline, "a deadline is read by the driver as a request to wait, and that wait spins")

	// The scrape ending is not the teardown ending.
	endScrape()
	select {
	case <-ctx.Done():
		t.Fatal("the scrape's cancellation cut the teardown short")
	case <-time.After(100 * time.Millisecond):
	}

	select {
	case <-ctx.Done():
	case <-time.After(disconnectTimeout + 10*time.Second):
		t.Fatal("the teardown context is never cancelled, so a disconnect with nothing to answer it never returns")
	}
}

// A deadline makes Disconnect busy-wait for checked-out connections; a cancel-only context does
// not. The deadline arm proves a connection was actually checked out.
func TestDisconnectDoesNotWaitForCheckedOutConnections(t *testing.T) {
	t.Parallel()

	const graceful = time.Second

	// A proxy per client, so both connect before either stalls.
	withHeldConnection := func() *mongo.Client {
		proxy := newStallingMongo(t, "127.0.0.1:"+tu.MongoDBS1PrimaryPort)

		client, err := connect(t.Context(), &Opts{URI: "mongodb://" + proxy.addr(), DirectConnect: true})
		require.NoError(t, err)

		gated := proxy.stall()
		go func() {
			_, _ = client.Database("admin").Collection("disconnect_test").
				CountDocuments(context.Background(), bson.M{})
		}()
		<-gated

		// The withheld message may be a heartbeat; give the count time to reach the proxy too.
		time.Sleep(200 * time.Millisecond)

		return client
	}

	control := withHeldConnection()
	subject := withHeldConnection()

	deadlineCtx, cancel := context.WithTimeout(t.Context(), graceful)
	defer cancel()

	start := time.Now()
	_ = control.Disconnect(deadlineCtx)
	withDeadline := time.Since(start)

	start = time.Now()
	_ = disconnectClient(t.Context(), subject)
	withCancel := time.Since(start)

	require.GreaterOrEqual(t, withDeadline, graceful,
		"a deadline did not hold Disconnect up, so no connection was checked out and this proves nothing")
	require.Less(t, withCancel, graceful/2,
		"Disconnect waited for checked-out connections, so it was handed a deadline")
}

// Concurrent checks from several scrape jobs failing on one event count as one failure.
func TestPooledClientCountsOneFailurePerRound(t *testing.T) {
	t.Parallel()

	pooled := &pooledClient{}

	gen := pooled.generation()
	var evictions atomic.Int32
	var wg sync.WaitGroup

	for range maxConsecutivePingFailures {
		wg.Go(func() {
			if pooled.fail(gen) {
				evictions.Add(1)
			}
		})
	}

	wg.Wait()
	require.Zero(t, evictions.Load(), "one round of concurrent failures was enough to evict the client")

	// Rounds that really are consecutive still count, and the last of them evicts.
	var evicted bool
	for range maxConsecutivePingFailures - 1 {
		evicted = pooled.fail(pooled.generation())
	}

	require.True(t, evicted, "consecutive failing rounds never reached the threshold")
}

// mongodb_up must be reported even when setup spent the scrape budget, and from a ping that
// actually ran rather than one failed instantly on the spent context.
func TestGeneralCollectorReportsUpAfterScrapeBudgetIsSpent(t *testing.T) {
	t.Parallel()

	upValue := func(t *testing.T, client *mongo.Client) float64 {
		t.Helper()

		// Spent before the collectors are described, as when setup ran it out.
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		registry := prometheus.NewRegistry()
		registry.MustRegister(newGeneralCollector(ctx, client, typeMongod, promslog.NewNopLogger()))

		families, err := registry.Gather()
		require.NoError(t, err)

		var up *dto.MetricFamily
		for _, family := range families {
			if family.GetName() == "mongodb_up" {
				up = family
			}
		}

		require.NotNil(t, up, "the scrape carried no mongodb_up at all, so nothing reports on this target")
		require.Len(t, up.GetMetric(), 1)

		return up.GetMetric()[0].GetGauge().GetValue()
	}

	t.Run("server answers", func(t *testing.T) {
		t.Parallel()

		client, err := connect(t.Context(), &Opts{
			URI:           "mongodb://127.0.0.1:" + tu.MongoDBS1PrimaryPort,
			DirectConnect: true,
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = client.Disconnect(context.Background()) })

		assert.InDelta(t, 1, upValue(t, client), 0.001,
			"a server that answers a probe was reported down because the scrape had run out of time")
	})

	t.Run("server does not answer", func(t *testing.T) {
		t.Parallel()

		// A client to a port nothing listens on, like one whose server went away.
		clientOpts := options.Client().ApplyURI("mongodb://127.0.0.1:1").
			SetDirect(true).
			SetServerSelectionTimeout(upProbeTimeout)

		client, err := mongo.Connect(t.Context(), clientOpts)
		require.NoError(t, err)
		t.Cleanup(func() { _ = client.Disconnect(context.Background()) })

		assert.InDelta(t, 0, upValue(t, client), 0.001, "an unreachable server was reported up")
	})
}

// A spent scrape keeps the last known cluster_role, or mongodb_up gets a second series and the
// watched one goes stale.
func TestRegistryKeepsClusterRoleWhenScrapeBudgetIsSpent(t *testing.T) {
	t.Parallel()

	e := New(&Opts{
		URI:           "mongodb://127.0.0.1:" + tu.MongoDBS1PrimaryPort,
		DirectConnect: true,
		Logger:        promslog.NewNopLogger(),
	})

	client, err := connect(t.Context(), e.opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Disconnect(context.Background()) })

	clusterRole := func(ctx context.Context) string {
		registry := e.makeRegistry(ctx, client, new(labelsGetterMock), *e.opts)

		families, err := registry.Gather()
		require.NoError(t, err)

		for _, family := range families {
			if family.GetName() != "mongodb_up" {
				continue
			}

			require.Len(t, family.GetMetric(), 1)

			return metricLabels(family.GetMetric()[0])["cluster_role"]
		}

		t.Fatal("the scrape carried no mongodb_up at all")

		return ""
	}

	require.Equal(t, string(typeMongod), clusterRole(t.Context()), "a scrape with budget to spare mislabelled the target")

	// Spent, as when setup ran it out.
	spent, cancel := context.WithCancel(t.Context())
	cancel()

	assert.Equal(t, string(typeMongod), clusterRole(spent),
		"the scrape that ran out of time labelled mongodb_up differently, retiring the series every other scrape publishes")
}

// Since MongoDB 8.1 buildInfo requires authentication, which an arbiter can't provide: it stores no users.
// makeRegistry runs on every scrape, so it must not warn about that on an arbiter.
func TestMakeRegistryBuildInfoWarning(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	testCases := []struct {
		name     string
		port     string
		wantWarn bool
	}{
		{name: "arbiter", port: tu.GetenvDefault("TEST_MONGODB_S2_ARBITER_PORT", "17012")},
		{name: "primary", port: tu.GetenvDefault("TEST_MONGODB_S2_PRIMARY_PORT", "17004"), wantWarn: true},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			logHandler := newErrorCountHandler(nil)
			exporterOpts := &Opts{
				Logger:           slog.New(logHandler),
				URI:              fmt.Sprintf("mongodb://127.0.0.1:%s/admin", tc.port),
				ConnectTimeoutMS: 1000,
				DirectConnect:    true,
			}

			client, err := connect(ctx, exporterOpts)
			require.NoError(t, err)
			t.Cleanup(func() {
				assert.NoError(t, client.Disconnect(ctx))
			})

			_, err = retrieveMongoDBBuildInfo(ctx, client, exporterOpts.Logger)
			if err == nil {
				t.Skip("buildInfo doesn't require authentication before MongoDB 8.1")
			}

			e := New(exporterOpts) //nolint:contextcheck // New takes no context.
			e.makeRegistry(ctx, client, new(labelsGetterMock), *e.opts)

			warned := false
			for _, r := range logHandler.logRecords {
				if r.Message == "Registry - Cannot get MongoDB buildInfo" {
					warned = true
				}
			}
			assert.Equal(t, tc.wantWarn, warned)
		})
	}
}

func TestMakeRegistrySkipsOptionalCollectorThatFailsToRegister(t *testing.T) {
	t.Parallel()

	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))

	for _, tc := range registryClashCases() {
		mt.Run(tc.name, func(mt *mtest.T) {
			mt.AddMockResponses(tc.replies...)
			assertRegistrySkipsCollector(mt, tc)
		})
	}
}

type registryClashCase struct {
	name      string
	opts      Opts
	replies   []bson.D
	collector string
	prefix    string
	wantError string
	healthy   map[string]float64
}

func registryStart(isMaster bson.D) []bson.D {
	return []bson.D{
		isMaster,
		mtest.CreateSuccessResponse(bson.E{Key: "version", Value: "8.0.0"}),
		mtest.CreateSuccessResponse(),
	}
}

func diagnosticDataReplies(data bson.D) []bson.D {
	return []bson.D{
		mtest.CreateSuccessResponse(bson.E{Key: "ismaster", Value: true}),
		mtest.CreateSuccessResponse(bson.E{Key: "ismaster", Value: true}),
		mtest.CreateSuccessResponse(bson.E{Key: "data", Value: data}),
		mtest.CreateSuccessResponse(bson.E{Key: "parsed", Value: bson.D{}}),
	}
}

//nolint:funlen
func registryClashCases() []registryClashCase {
	primary := registryStart(mtest.CreateSuccessResponse(bson.E{Key: "ismaster", Value: true}))
	fcv := []bson.D{mtest.CreateSuccessResponse(bson.E{Key: "featureCompatibilityVersion", Value: bson.D{{Key: "version", Value: "8.0"}}})}
	fcvServed := map[string]float64{"mongodb_fcv_feature_compatibility_version": 8}
	twoDatabases := mtest.CreateSuccessResponse(bson.E{Key: "databases", Value: bson.A{
		bson.D{{Key: "name", Value: "db1"}},
		bson.D{{Key: "name", Value: "db2"}},
	}})
	oneDatabase := mtest.CreateSuccessResponse(bson.E{Key: "databases", Value: bson.A{bson.D{{Key: "name", Value: "db1"}}}})
	helpClash := "inconsistent label names or help strings"
	registered := "previously registered descriptor"

	return []registryClashCase{
		{
			name: "dbstats help clash across databases",
			opts: Opts{EnableDBStats: true, EnableFCV: true},
			replies: slices.Concat(primary, []bson.D{
				twoDatabases,
				mtest.CreateSuccessResponse(bson.E{Key: "a_b", Value: int32(1)}),
				mtest.CreateSuccessResponse(bson.E{Key: "a b", Value: int32(2)}),
			}, fcv),
			collector: "dbstats", prefix: "mongodb_dbstats_", wantError: helpClash, healthy: fcvServed,
		},
		{
			name: "collstats help clash across collections",
			opts: Opts{EnableCollStats: true, CollStatsNamespaces: []string{"db1.c1", "db1.c2"}, EnableFCV: true},
			replies: slices.Concat(primary, []bson.D{
				oneDatabase,
				mtest.CreateCursorResponse(0, "db1.$cmd.listCollections", mtest.FirstBatch,
					bson.D{{Key: "name", Value: "c1"}, {Key: "type", Value: "collection"}},
					bson.D{{Key: "name", Value: "c2"}, {Key: "type", Value: "collection"}}),
				mtest.CreateCursorResponse(0, "db1.c1", mtest.FirstBatch, bson.D{{Key: "a_b", Value: int32(1)}}),
				mtest.CreateCursorResponse(0, "db1.c2", mtest.FirstBatch, bson.D{{Key: "a b", Value: int32(2)}}),
			}, fcv),
			collector: "collstats", prefix: "mongodb_collstats_", wantError: helpClash, healthy: fcvServed,
		},
		{
			name: "top help clash across namespaces",
			opts: Opts{EnableTopMetrics: true, EnableFCV: true},
			replies: slices.Concat(primary, []bson.D{mtest.CreateSuccessResponse(bson.E{Key: "totals", Value: bson.D{
				{Key: "db1.c1", Value: bson.D{{Key: "a_b", Value: bson.D{{Key: "count", Value: int32(1)}}}}},
				{Key: "db1.c2", Value: bson.D{{Key: "a b", Value: bson.D{{Key: "count", Value: int32(2)}}}}},
			}})}, fcv),
			collector: "top", prefix: "mongodb_top_", wantError: helpClash, healthy: fcvServed,
		},
		{
			name: "replset config help clash",
			opts: Opts{EnableReplicasetConfig: true, EnableFCV: true},
			replies: slices.Concat(primary, []bson.D{mtest.CreateSuccessResponse(bson.E{Key: "config", Value: bson.D{
				{Key: "a_b", Value: int32(1)},
				{Key: "a", Value: bson.D{{Key: "b", Value: int32(2)}}},
			}})}, fcv),
			collector: "replset_config", prefix: "mongodb_rs_cfg_", wantError: helpClash, healthy: fcvServed,
		},
		{
			name:      "diagnostic data clash with the general mongodb_up",
			opts:      Opts{EnableDiagnosticData: true, EnableFCV: true},
			replies:   slices.Concat(primary, diagnosticDataReplies(bson.D{{Key: "up", Value: int32(5)}}), fcv),
			collector: "diagnostic_data", wantError: registered, healthy: fcvServed,
		},
		{
			name:      "replset status clash with the general mongodb_up",
			opts:      Opts{EnableReplicasetStatus: true, EnableFCV: true},
			replies:   slices.Concat(primary, []bson.D{mtest.CreateSuccessResponse(bson.E{Key: "up", Value: int32(7)})}, fcv),
			collector: "replset_status", wantError: registered, healthy: fcvServed,
		},
		{
			name: "fcv clash with diagnostic data",
			opts: Opts{EnableDiagnosticData: true, EnableFCV: true},
			replies: slices.Concat(primary, diagnosticDataReplies(bson.D{
				{Key: "fcv", Value: bson.D{{Key: "feature_compatibility_version", Value: int32(5)}}},
			}), fcv),
			collector: "fcv", wantError: registered,
			healthy: map[string]float64{"mongodb_fcv_feature_compatibility_version": 5},
		},
		{
			name: "currentop clash with diagnostic data",
			opts: Opts{EnableDiagnosticData: true, EnableCurrentopMetrics: true, EnableFCV: true},
			replies: slices.Concat(primary, diagnosticDataReplies(bson.D{
				{Key: "currentop", Value: bson.D{{Key: "fsync_lock_state", Value: int32(1)}}},
			}), []bson.D{mtest.CreateSuccessResponse(bson.E{Key: "inprog", Value: bson.A{}})}, fcv),
			collector: "currentop", wantError: registered, healthy: fcvServed,
		},
		{
			name: "profile clash with diagnostic data",
			opts: Opts{EnableDiagnosticData: true, EnableProfile: true, ProfileTimeTS: 30, EnableFCV: true},
			replies: slices.Concat(primary, diagnosticDataReplies(bson.D{
				{Key: "profile_slow_query", Value: bson.D{{Key: "count", Value: int32(9)}}},
			}), []bson.D{
				oneDatabase,
				mtest.CreateCursorResponse(0, "db1.system.profile", mtest.FirstBatch, bson.D{{Key: "n", Value: int32(2)}}),
			}, fcv),
			collector: "profile", wantError: registered,
			healthy: map[string]float64{"mongodb_fcv_feature_compatibility_version": 8, "mongodb_profile_slow_query_count": 9},
		},
		{
			name: "pbm clash with diagnostic data",
			opts: Opts{EnableDiagnosticData: true, EnablePBMMetrics: true, EnableFCV: true},
			replies: slices.Concat(primary, diagnosticDataReplies(bson.D{
				{Key: "pbm", Value: bson.D{{Key: "cluster_backup_configured", Value: int32(7)}}},
			}), fcv, []bson.D{
				mtest.CreateSuccessResponse(bson.E{Key: "ismaster", Value: true}),
				mtest.CreateSuccessResponse(bson.E{Key: "parsed", Value: bson.D{}}),
				mtest.CreateCursorResponse(0, "admin.pbmConfig", mtest.FirstBatch),
			}),
			collector: "pbm", wantError: registered,
			healthy: map[string]float64{"mongodb_fcv_feature_compatibility_version": 8, "mongodb_pbm_cluster_backup_configured": 7},
		},
		{
			name: "shards clash with diagnostic data on mongos",
			opts: Opts{EnableDiagnosticData: true, EnableShards: true},
			replies: slices.Concat(registryStart(mtest.CreateSuccessResponse(
				bson.E{Key: "ismaster", Value: true}, bson.E{Key: "msg", Value: "isdbgrid"},
			)), diagnosticDataReplies(bson.D{{Key: "mongos_sharding_chunks_total", Value: int32(3)}}), []bson.D{
				mtest.CreateCursorResponse(0, "config.chunks", mtest.FirstBatch, bson.D{{Key: "n", Value: int32(4)}}),
				mtest.CreateCursorResponse(0, "config.chunks", mtest.FirstBatch),
				mtest.CreateSuccessResponse(bson.E{Key: "databases", Value: bson.A{}}),
			}),
			collector: "shards", wantError: registered,
			healthy: map[string]float64{"mongodb_mongos_sharding_chunks_total": 3},
		},
	}
}

func assertRegistrySkipsCollector(mt *mtest.T, tc registryClashCase) {
	mt.Helper()

	logHandler := newErrorCountHandler(nil)
	opts := tc.opts
	opts.Logger = slog.New(logHandler)
	e := New(&opts)

	var registry *prometheus.Registry
	require.NotPanics(mt, func() {
		registry = e.makeRegistry(mt.Context(), mt.Client, labelsGetterMock{}, *e.opts)
	})

	families, err := registry.Gather()
	require.NoError(mt, err)

	served := make(map[string]float64)
	for _, family := range families {
		if tc.prefix != "" {
			assert.NotContains(mt, family.GetName(), tc.prefix, "the collector that failed to register was still served")
		}
		metric := family.GetMetric()[0]
		served[family.GetName()] = metric.GetGauge().GetValue() + metric.GetUntyped().GetValue() + metric.GetCounter().GetValue()
	}
	assert.InDelta(mt, 1.0, served["mongodb_up"], 0)
	for name, value := range tc.healthy {
		assert.InDelta(mt, value, served[name], 0, "a healthy collector was dropped too: %s", name)
	}

	var collectorErrors []string
	for _, r := range logHandler.logRecords {
		attrs := make(map[string]string)
		r.Attrs(func(a slog.Attr) bool {
			attrs[a.Key] = a.Value.String()

			return true
		})
		if r.Level == slog.LevelError && attrs["collector"] != "" {
			collectorErrors = append(collectorErrors, attrs["collector"]+": "+attrs["error"])
		}
	}
	require.Len(mt, collectorErrors, 1, "want exactly one error, naming the skipped collector")
	assert.True(mt, strings.HasPrefix(collectorErrors[0], tc.collector+": "), collectorErrors[0])
	assert.Contains(mt, collectorErrors[0], tc.wantError)
}
