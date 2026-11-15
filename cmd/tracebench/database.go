package main

import (
	"context"
	"encoding/json"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// PG17 moved checkpoint counters, and PG18 moved WAL I/O timers. Normalize
// the columns in SQL while retaining each view's reset epoch. Disabled timing
// is null so a later report cannot mistake it for a zero-latency disk.
func postgresSnapshotSQL(version int) string {
	checkpoints := "pg_stat_checkpointer"
	checkpointFields := "'requested',c.num_requested,'timed',c.num_timed,'write_ms',c.write_time,'sync_ms',c.sync_time"
	if version < 170000 {
		checkpoints = "pg_stat_bgwriter"
		checkpointFields = "'requested',c.checkpoints_req,'timed',c.checkpoints_timed,'write_ms',c.checkpoint_write_time,'sync_ms',c.checkpoint_sync_time"
	}
	io := `jsonb_build_object('reset',w.stats_reset,'write_ms',CASE WHEN timing THEN w.wal_write_time END,'sync_ms',CASE WHEN timing THEN w.wal_sync_time END)`
	if version >= 180000 {
		io = `(SELECT jsonb_build_object('reset',max(stats_reset),'write_ms',CASE WHEN timing THEN sum(write_time) END,'sync_ms',CASE WHEN timing THEN sum(fsync_time) END) FROM pg_stat_io WHERE object='wal')`
	}
	return `SELECT jsonb_build_object('wal',jsonb_build_object('reset',w.stats_reset,'bytes',w.wal_bytes,'full_page_images',w.wal_fpi,'buffers_full',w.wal_buffers_full),
		'checkpoint',jsonb_build_object('reset',c.stats_reset,` + checkpointFields + `),'wal_io',` + io + `)
		FROM pg_stat_wal w CROSS JOIN ` + checkpoints + ` c CROSS JOIN (SELECT current_setting('track_wal_io_timing')::boolean AS timing) settings`
}

type boundaryStats struct {
	Requested time.Time                 `json:"requested_at"`
	Received  time.Time                 `json:"received_at"`
	Postgres  json.RawMessage           `json:"postgres"`
	Pools     map[string]map[string]any `json:"pools"`
}

func boundarySnapshot(ctx context.Context, observer, writer, api *pgxpool.Pool, version int) (boundaryStats, error) {
	snapshot := boundaryStats{Requested: time.Now().UTC()}
	if err := observer.QueryRow(ctx, postgresSnapshotSQL(version)).Scan(&snapshot.Postgres); err != nil {
		return snapshot, err
	}
	pools := map[string]*pgxpool.Pool{"shared": writer}
	if writer != api {
		pools = map[string]*pgxpool.Pool{"writer": writer, "api": api}
	}
	snapshot.Pools = make(map[string]map[string]any, len(pools))
	for name, pool := range pools {
		s := pool.Stat()
		snapshot.Pools[name] = map[string]any{"acquires": s.AcquireCount(), "empty_acquires": s.EmptyAcquireCount(),
			"empty_wait_ms": float64(s.EmptyAcquireWaitTime()) / float64(time.Millisecond)}
	}
	snapshot.Received = time.Now().UTC()
	return snapshot, nil
}
