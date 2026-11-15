package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"

	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/store"
	"github.com/jackc/pgx/v5/pgxpool"
)

// All timing, relation sizes and production metrics have been captured before
// adding this source. Its two rows are separate from the workload counts.
func checkPublishedEvents(ctx context.Context, pool *pgxpool.Pool, dir, url, token, id string) error {
	var events, payloads, legacyReceipts int64
	if err := pool.QueryRow(ctx, `SELECT count(*),count(canonical_payload),(SELECT count(*) FROM trace_event_payloads) FROM trace_events`).Scan(&events, &payloads, &legacyReceipts); err != nil {
		return err
	}
	// The benchmark starts on a fresh schema. Each workload row must have
	// its original on the event itself and no duplicate in the legacy table.
	if events == 0 || events != payloads || legacyReceipts != 0 {
		return fmt.Errorf("workload has %d events, %d inline originals, %d legacy receipts", events, payloads, legacyReceipts)
	}
	const source = "postcheck"
	b := batch(id, source, 0, 2, sha256.New())
	b.Events[1].SourceSeq = 2 // complete records at file offsets 0..2050, with source sequence 1 missing
	insert, err := store.AppendTraceBatch(ctx, pool, b)
	if err != nil {
		return err
	}
	if insert.Inserted != 2 || insert.Duplicates != 0 {
		return fmt.Errorf("unexpected probe insert acknowledgement: %+v", insert)
	}
	replay, err := store.AppendTraceBatch(ctx, pool, b)
	if err != nil {
		return err
	}
	if replay.Inserted != 0 || replay.Duplicates != 2 || replay.NextCursor != insert.NextCursor {
		return fmt.Errorf("replay changed confirmed stream: %+v", replay)
	}
	conflict := b
	conflict.Events = slices.Clone(b.Events)
	conflict.Events[1].Payload = b.Events[0].Payload
	conflict.Events[1].SHA256 = b.Events[0].SHA256
	line := string(b.Events[0].Payload) + "\n"
	conflict.PrefixSHA256 = domain.SHA256([]byte(line + line))
	if _, err := store.AppendTraceBatch(ctx, pool, conflict); !errors.Is(err, store.ErrTraceConflict) {
		return fmt.Errorf("expected changed payload to conflict, got %v", err)
	}

	// Fetch one extra row so that a duplicate after the expected cursor is visible.
	endpoint := fmt.Sprintf("%s/api/v2/attempts/%s/events?after=%d&limit=3", url, id, insert.NextCursor-2)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("probe read returned HTTP %d", res.StatusCode)
	}
	var page domain.TracePage
	if err := json.NewDecoder(res.Body).Decode(&page); err != nil {
		return err
	}
	if len(page.Items) != 2 || page.HasMore || page.NextCursor != insert.NextCursor {
		return fmt.Errorf("unexpected published rows=%d cursor=%d more=%t", len(page.Items), page.NextCursor, page.HasMore)
	}
	for i, row := range page.Items {
		want := b.Events[i]
		if row.AttemptID != id || row.SourceID != source || row.SourceSeq != want.SourceSeq ||
			row.IngestSeq != insert.NextCursor-1+int64(i) || row.SHA256 != want.SHA256 || !bytes.Equal(row.Payload, want.Payload) {
			return fmt.Errorf("probe read differs from original source sequence %d", want.SourceSeq)
		}
	}
	wantGap := domain.TraceGap{SourceID: source, First: 1, Last: 1}
	if len(page.MissingRanges) != 1 || page.MissingRanges[0] != wantGap {
		return fmt.Errorf("unexpected published missing ranges: %+v", page.MissingRanges)
	}
	offset := slices.IndexFunc(page.Sources, func(o domain.TraceOffset) bool { return o.SourceID == source })
	if offset < 0 || page.Sources[offset].ByteOffset != b.EndOffset || page.Sources[offset].SHA256 != b.PrefixSHA256 {
		return errors.New("probe read differs from confirmed file offset or prefix")
	}
	return writeJSON(filepath.Join(dir, "correctness.json"), map[string]any{
		"workload_events": events, "workload_canonical_payloads": payloads,
		"workload_legacy_receipts": legacyReceipts,
		"probe_extra_events":       insert.Inserted, "probe_replay_duplicates": replay.Duplicates,
		"conflicting_payload_rejected": true, "original_events_read_back": len(page.Items),
		"confirmed_offset": page.Sources[offset], "missing_ranges": page.MissingRanges,
	})
}
