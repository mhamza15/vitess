/*
Copyright 2026 The Vitess Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package workflow

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"vitess.io/vitess/go/vt/key"
	"vitess.io/vitess/go/vt/logutil"
	"vitess.io/vitess/go/vt/topo"
	"vitess.io/vitess/go/vt/topo/memorytopo"
	"vitess.io/vitess/go/vt/vttablet/tmclient"

	binlogdatapb "vitess.io/vitess/go/vt/proto/binlogdata"
	topodatapb "vitess.io/vitess/go/vt/proto/topodata"
)

// inFlight tracks how many calls run at the same time.
type inFlight struct {
	current atomic.Int64
	peak    atomic.Int64
}

// run sleeps for latency and counts the call as in flight meanwhile.
func (f *inFlight) run(latency time.Duration) {
	current := f.current.Add(1)
	defer f.current.Add(-1)
	for peak := f.peak.Load(); current > peak && !f.peak.CompareAndSwap(peak, current); peak = f.peak.Load() {
	}
	time.Sleep(latency)
}

// slowTopoFactory creates memorytopo connections that take a fixed time for
// each read, write and lock check on the global topo server, and for each read
// on a cell's.
type slowTopoFactory struct {
	*memorytopo.Factory

	globalRead time.Duration
	cellRead   time.Duration
	write      time.Duration
	lockCheck  time.Duration

	// writes tracks the concurrent writes to the global topo server.
	writes inFlight

	// lockChecks tracks the concurrent lock checks on the global topo server.
	lockChecks inFlight
}

func (f *slowTopoFactory) Create(cell, serverAddr, root string) (topo.Conn, error) {
	conn, err := f.Factory.Create(cell, serverAddr, root)
	if err != nil {
		return nil, err
	}
	if cell == topo.GlobalCell {
		return &slowTopoConn{Conn: conn, factory: f, read: f.globalRead, write: f.write}, nil
	}
	return &slowTopoConn{Conn: conn, factory: f, read: f.cellRead}, nil
}

type slowTopoConn struct {
	topo.Conn
	factory *slowTopoFactory
	read    time.Duration
	write   time.Duration
}

func (c *slowTopoConn) Get(ctx context.Context, filePath string) ([]byte, topo.Version, error) {
	time.Sleep(c.read)
	return c.Conn.Get(ctx, filePath)
}

func (c *slowTopoConn) List(ctx context.Context, filePathPrefix string) ([]topo.KVInfo, error) {
	time.Sleep(c.read)
	return c.Conn.List(ctx, filePathPrefix)
}

func (c *slowTopoConn) ListDir(ctx context.Context, dirPath string, full bool) ([]topo.DirEntry, error) {
	time.Sleep(c.read)
	return c.Conn.ListDir(ctx, dirPath, full)
}

func (c *slowTopoConn) Update(ctx context.Context, filePath string, contents []byte, version topo.Version) (topo.Version, error) {
	c.factory.writes.run(c.write)
	return c.Conn.Update(ctx, filePath, contents, version)
}

func (c *slowTopoConn) Lock(ctx context.Context, dirPath, contents string) (topo.LockDescriptor, error) {
	ld, err := c.Conn.Lock(ctx, dirPath, contents)
	if err != nil {
		return nil, err
	}
	return &slowTopoLock{LockDescriptor: ld, factory: c.factory}, nil
}

type slowTopoLock struct {
	topo.LockDescriptor
	factory *slowTopoFactory
}

func (l *slowTopoLock) Check(ctx context.Context) error {
	l.factory.lockChecks.run(l.factory.lockCheck)
	return l.LockDescriptor.Check(ctx)
}

// slowRefreshTMClient takes a fixed time for each RefreshState call.
type slowRefreshTMClient struct {
	tmclient.TabletManagerClient
	latency time.Duration
}

func (c *slowRefreshTMClient) RefreshState(context.Context, *topodatapb.Tablet) error {
	time.Sleep(c.latency)
	return nil
}

// BenchmarkSwitchDeniedTables measures the step of a MoveTables traffic switch
// that updates the denied tables of every source and target shard and refreshes
// their tablets, for a move from 256 to 512 shards with three tablets each and
// a remote topo server. A switch runs this step twice while writes are blocked.
func BenchmarkSwitchDeniedTables(b *testing.B) {
	for _, globalRead := range []time.Duration{70 * time.Millisecond, 105 * time.Millisecond} {
		b.Run("read="+globalRead.String(), func(b *testing.B) {
			benchmarkSwitchDeniedTables(b, globalRead)
		})
	}
}

func benchmarkSwitchDeniedTables(b *testing.B, globalRead time.Duration) {
	const (
		sourceKeyspace = "sourceks"
		targetKeyspace = "targetks"
		sourceShards   = 256
		targetShards   = 512
	)
	ctx := b.Context()
	cells := []string{"zone1", "zone2", "zone3"}
	setupTS, memFactory := memorytopo.NewServerAndFactory(ctx, cells...)
	b.Cleanup(setupTS.Close)

	uid := uint32(0)
	createShards := func(keyspace string, count int) []*topo.ShardInfo {
		require.NoError(b, setupTS.CreateKeyspace(ctx, keyspace, &topodatapb.Keyspace{}))
		names, err := key.GenerateShardRanges(count, 0)
		require.NoError(b, err)
		shards := make([]*topo.ShardInfo, 0, count)
		for _, name := range names {
			require.NoError(b, setupTS.CreateShard(ctx, keyspace, name))
			for _, cell := range cells {
				uid++
				require.NoError(b, setupTS.CreateTablet(ctx, &topodatapb.Tablet{
					Alias:    &topodatapb.TabletAlias{Cell: cell, Uid: uid},
					Hostname: "localhost",
					Keyspace: keyspace,
					Shard:    name,
					Type:     topodatapb.TabletType_REPLICA,
				}))
			}
			si, err := setupTS.GetShard(ctx, keyspace, name)
			require.NoError(b, err)
			shards = append(shards, si)
		}
		return shards
	}
	sources := make(map[string]*MigrationSource, sourceShards)
	for _, si := range createShards(sourceKeyspace, sourceShards) {
		sources[si.ShardName()] = &MigrationSource{si: si}
	}
	targets := make(map[string]*MigrationTarget, targetShards)
	for _, si := range createShards(targetKeyspace, targetShards) {
		targets[si.ShardName()] = &MigrationTarget{si: si}
	}

	factory := &slowTopoFactory{
		Factory:    memFactory,
		globalRead: globalRead,
		cellRead:   2 * time.Millisecond,
		write:      70 * time.Millisecond,
		lockCheck:  35 * time.Millisecond,
	}
	topoServer, err := topo.NewWithFactory(factory, "" /* serverAddress */, "" /* root */)
	require.NoError(b, err)
	b.Cleanup(topoServer.Close)
	ts := &trafficSwitcher{
		ws:             &Server{ts: topoServer, tmc: &slowRefreshTMClient{latency: 5 * time.Millisecond}},
		logger:         logutil.NewMemoryLogger(),
		migrationType:  binlogdatapb.MigrationType_TABLES,
		sourceKeyspace: sourceKeyspace,
		targetKeyspace: targetKeyspace,
		sources:        sources,
		targets:        targets,
		tables:         []string{"t1", "t2"},
	}
	for _, keyspace := range []string{sourceKeyspace, targetKeyspace} {
		lockCtx, unlock, err := topoServer.LockKeyspace(ctx, keyspace, b.Name())
		require.NoError(b, err)
		b.Cleanup(func() {
			var unlockErr error
			unlock(&unlockErr)
			require.NoError(b, unlockErr)
		})
		ctx = lockCtx
	}

	backward := false
	for b.Loop() {
		require.NoError(b, ts.switchDeniedTables(ctx, backward))
		backward = !backward
	}
	b.ReportMetric(float64(factory.lockChecks.peak.Load()), "peak-lock-checks")
	b.ReportMetric(float64(factory.writes.peak.Load()), "peak-writes")
}
