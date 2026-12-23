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

package topo_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"vitess.io/vitess/go/vt/key"
	"vitess.io/vitess/go/vt/topo"
	"vitess.io/vitess/go/vt/topo/memorytopo"

	topodatapb "vitess.io/vitess/go/vt/proto/topodata"
)

// heldCheckFactory creates memorytopo connections whose lock checks are held
// until the test releases them.
type heldCheckFactory struct {
	*memorytopo.Factory

	// started receives a value when a lock check begins.
	started chan struct{}

	// release lets one held lock check proceed for each value sent, and all of
	// them once it is closed.
	release chan struct{}
}

func (f *heldCheckFactory) Create(cell, serverAddr, root string) (topo.Conn, error) {
	conn, err := f.Factory.Create(cell, serverAddr, root)
	if err != nil {
		return nil, err
	}
	return &heldCheckConn{Conn: conn, factory: f}, nil
}

type heldCheckConn struct {
	topo.Conn
	factory *heldCheckFactory
}

func (c *heldCheckConn) Lock(ctx context.Context, dirPath, contents string) (topo.LockDescriptor, error) {
	ld, err := c.Conn.Lock(ctx, dirPath, contents)
	if err != nil {
		return nil, err
	}
	return &heldCheckLock{LockDescriptor: ld, factory: c.factory}, nil
}

type heldCheckLock struct {
	topo.LockDescriptor
	factory *heldCheckFactory
}

func (l *heldCheckLock) Check(ctx context.Context) error {
	l.factory.started <- struct{}{}
	select {
	case <-l.factory.release:
		return l.LockDescriptor.Check(ctx)
	case <-ctx.Done():
		return ctx.Err()
	}
}

// receive returns the next value from ch, and fails the test if none arrives
// in time.
func receive[T any](t *testing.T, ch <-chan T, msgAndArgs ...any) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(30 * time.Second):
		require.FailNow(t, "timed out", msgAndArgs...)
		panic("unreachable")
	}
}

// heldUpdates is a set of shard record updates that share one keyspace lock.
type heldUpdates struct {
	factory *heldCheckFactory

	// results receives the error of each update when it returns.
	results chan error

	// updatedShards returns how many shard records the updates changed.
	updatedShards func() int
}

// startHeldUpdates locks a keyspace, starts one denied tables update for each
// of its numShards shards, and returns once the lock checks of all the updates
// are in flight together.
func startHeldUpdates(t *testing.T, numShards int) *heldUpdates {
	const keyspace = "ks"
	ctx := t.Context()
	setupTS, memFactory := memorytopo.NewServerAndFactory(ctx, "zone1")
	t.Cleanup(setupTS.Close)
	shards, err := key.GenerateShardRanges(numShards, 0)
	require.NoError(t, err)
	require.NoError(t, setupTS.CreateKeyspace(ctx, keyspace, &topodatapb.Keyspace{}))
	for _, shard := range shards {
		require.NoError(t, setupTS.CreateShard(ctx, keyspace, shard))
	}

	factory := &heldCheckFactory{
		Factory: memFactory,
		started: make(chan struct{}, numShards),
		release: make(chan struct{}),
	}
	ts, err := topo.NewWithFactory(factory, "" /* serverAddress */, "" /* root */)
	require.NoError(t, err)
	t.Cleanup(ts.Close)
	lockCtx, unlock, err := ts.LockKeyspace(ctx, keyspace, t.Name())
	require.NoError(t, err)
	t.Cleanup(func() {
		var unlockErr error
		unlock(&unlockErr)
		assert.NoError(t, unlockErr)
	})

	results := make(chan error, numShards)
	for _, shard := range shards {
		go func() {
			_, err := ts.UpdateShardFields(lockCtx, keyspace, shard, func(si *topo.ShardInfo) error {
				return si.UpdateDeniedTables(lockCtx, topo.UpdateDeniedTablesOpts{
					AllowCreate: true,
					Tables:      []string{"t1"},
					TabletType:  topodatapb.TabletType_PRIMARY,
				})
			})
			results <- err
		}()
	}
	for i := range numShards {
		receive(t, factory.started, "only %d of %d lock checks are in flight together", i, numShards)
	}

	return &heldUpdates{
		factory: factory,
		results: results,
		updatedShards: func() int {
			updated := 0
			for _, shard := range shards {
				si, err := setupTS.GetShard(ctx, keyspace, shard)
				require.NoError(t, err)
				if si.GetTabletControl(topodatapb.TabletType_PRIMARY) != nil {
					updated++
				}
			}
			return updated
		},
	}
}

// TestLockChecksRunConcurrently checks that shard record updates under one
// keyspace lock do not wait for each other's lock checks: every update's check
// is in flight before any of them returns.
func TestLockChecksRunConcurrently(t *testing.T) {
	const numShards = 8
	updates := startHeldUpdates(t, numShards)
	require.Zero(t, updates.updatedShards(), "a shard record was updated before its lock check returned")

	close(updates.factory.release)
	for range numShards {
		require.NoError(t, receive(t, updates.results))
	}
	require.Equal(t, numShards, updates.updatedShards())
}

// TestLostLockFailsWaitingUpdates checks that when a keyspace lock is lost
// partway through a set of concurrent shard record updates, every update whose
// lock check has not returned yet fails and leaves its shard record unchanged.
func TestLostLockFailsWaitingUpdates(t *testing.T) {
	const (
		numShards     = 8
		updatedBefore = 3
	)
	updates := startHeldUpdates(t, numShards)
	for range updatedBefore {
		updates.factory.release <- struct{}{}
		require.NoError(t, receive(t, updates.results))
	}

	updates.factory.AddOperationError(memorytopo.CheckLock, ".*", topo.NewError(topo.NoNode, "lease"))
	close(updates.factory.release)
	for range numShards - updatedBefore {
		err := receive(t, updates.results)
		require.True(t, topo.IsErrType(err, topo.NoNode), "update after the lock was lost: %v", err)
	}
	require.Equal(t, updatedBefore, updates.updatedShards())
}
