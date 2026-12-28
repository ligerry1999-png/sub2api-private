//go:build rehearsal

package repository

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

// Only an owned Unix socket is used. Exercise the actual Lua queue against
// Redis with durable writes and a hard crash, without reading host settings.
func TestImageQueueCrashRehearsal(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "image-redis-")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, os.RemoveAll(dir)) })
	socket := filepath.Join(dir, "q.sock")
	redisBin, err := exec.LookPath("redis-server")
	require.NoError(t, err)
	cfg := &config.Config{Gateway: config.GatewayConfig{AsyncImageQueue: config.AsyncImageQueueConfig{
		Enabled: true, ReadyKey: "drill:ready", DelayedKey: "drill:delayed", ActiveKey: "drill:active",
		PauseKey: "drill:pause", InflightKeyPrefix: "drill:job:", IdempotencyKeyPrefix: "drill:receipt:",
	}}}
	ctx := context.Background()
	start := func() (service.OpenAIImageJobQueue, *redis.Client, func()) {
		cmd := exec.Command(redisBin, "--port", "0", "--unixsocket", socket, "--unixsocketperm", "700",
			"--dir", dir, "--appendonly", "yes", "--appendfsync", "always", "--save", "", "--daemonize", "no")
		cmd.Dir = dir
		require.NoError(t, cmd.Start())
		rdb := redis.NewClient(&redis.Options{Network: "unix", Addr: socket, MaxRetries: -1})
		stop := func() {
			if cmd.ProcessState != nil {
				return
			}
			require.NoError(t, rdb.Close())
			require.NoError(t, cmd.Process.Kill())
			_ = cmd.Wait()
		}
		t.Cleanup(stop)
		require.Eventually(t, func() bool { return rdb.Ping(ctx).Err() == nil }, 5*time.Second, 25*time.Millisecond)
		return NewOpenAIImageJobQueue(rdb, cfg), rdb, stop
	}
	q, rdb, crash := start()
	const count = 40
	id := func(i int) string { return fmt.Sprintf("imgjob_local_%03d", i) }
	for i := 0; i < count; i++ {
		if i == 20 {
			require.NoError(t, q.Pause(ctx, time.Minute))
		}
		winner, claimed, err := q.ClaimIdempotency(ctx, fmt.Sprint(i), id(i))
		require.NoError(t, err)
		require.True(t, claimed)
		require.Equal(t, id(i), winner)
		added, err := q.Enqueue(ctx, id(i))
		require.NoError(t, err)
		require.True(t, added)
		if i < 3 {
			lease, err := q.Reserve(ctx, time.Second)
			require.NoError(t, err)
			require.Equal(t, id(i), lease.JobID)
			switch i {
			case 0:
				require.NoError(t, q.Ack(ctx, lease.JobID))
			case 1:
				require.NoError(t, q.RequeueAfter(ctx, lease.JobID, time.Hour))
			case 2:
				require.NoError(t, q.Heartbeat(ctx, lease.JobID))
			}
		}
	}
	_, err = q.Reserve(ctx, time.Millisecond)
	require.ErrorIs(t, err, service.ErrOpenAIImageJobQueueEmpty)
	require.EqualValues(t, 37, rdb.LLen(ctx, "drill:ready").Val())
	crash()
	q, rdb, _ = start()
	paused, err := q.IsPaused(ctx)
	require.NoError(t, err)
	require.True(t, paused)
	require.EqualValues(t, 1, rdb.ZCard(ctx, "drill:active").Val())
	require.EqualValues(t, 1, rdb.ZCard(ctx, "drill:delayed").Val())
	for i := 0; i < count; i++ {
		original, err := q.LookupIdempotency(ctx, fmt.Sprint(i))
		require.NoError(t, err)
		require.Equal(t, id(i), original)
		winner, claimed, err := q.ClaimIdempotency(ctx, fmt.Sprint(i), "imgjob_replay")
		require.NoError(t, err)
		require.False(t, claimed)
		require.Equal(t, original, winner)
		if i != 0 {
			// Simulate two consecutive process starts scanning the same disk jobs.
			require.NoError(t, q.Restore(ctx, original))
			require.NoError(t, q.Restore(ctx, original))
		}
	}
	_, err = q.Reserve(ctx, time.Millisecond)
	require.ErrorIs(t, err, service.ErrOpenAIImageJobQueueEmpty)
	require.NoError(t, q.Resume(ctx))
	seen := map[string]bool{}
	for i := 1; i < count; i++ {
		next, err := q.Reserve(ctx, time.Second)
		require.NoError(t, err)
		require.NotEqual(t, id(0), next.JobID)
		require.False(t, seen[next.JobID])
		seen[next.JobID] = true
		require.NoError(t, q.Ack(ctx, next.JobID))
	}
	require.Len(t, seen, count-1)
	_, err = q.Reserve(ctx, time.Millisecond)
	require.ErrorIs(t, err, service.ErrOpenAIImageJobQueueEmpty)
	require.Zero(t, rdb.ZCard(ctx, "drill:active").Val())
	require.Zero(t, rdb.ZCard(ctx, "drill:delayed").Val())
}
