package service

import (
	"agentcontrolplane/internal/meter"
	"agentcontrolplane/internal/runner"
	"agentcontrolplane/internal/store"
	"context"
	"errors"
	"os"
	"time"
)

func (s *Service) OperationCredential(e runner.ExecutionV2) (string, error) {
	c := e.Run.Snapshot.Config
	if s.meterKey == "" || c.Metering == nil || !c.Metering.Valid() || c.Metering.URL != s.MeterURL {
		return "", errors.New("unregistered metering endpoint")
	}
	return store.UsageToken(s.meterKey, s.deployment(), e.Run.Owner, e.Run.InputSHA256), nil
}
func (s *Service) ReconcileUsage(ctx context.Context) error {
	var replayErr error
	if dir := os.Getenv("ACP_METER_RECEIPT_ROOT"); dir != "" {
		replayErr = meter.Replay(ctx, dir, func(ctx context.Context, id string, e store.UsageEvidence) error {
			return store.RecordUsage(ctx, s.Pool, id, e)
		})
	}
	return errors.Join(replayErr, store.New(s.Pool).ReconcileUsage(ctx, s.deployment()))
}
func (s *Service) AttemptUsage(ctx context.Context, id string, cut time.Time, offset, limit int) (store.UsagePage, error) {
	id, err := normalizeID(id)
	if err != nil {
		return store.UsagePage{}, err
	}
	if offset < 0 || limit < 1 || limit > 100 {
		return store.UsagePage{}, problem(422, "invalid_page", "invalid usage page")
	}
	tx, err := store.BeginRead(ctx, s.Pool)
	if err != nil {
		return store.UsagePage{}, translate(err)
	}
	defer tx.Rollback(context.Background())
	st := store.New(tx)
	now, err := st.AssessmentCutoff(ctx)
	if err != nil {
		return store.UsagePage{}, translate(err)
	}
	if cut.IsZero() {
		cut = now
	} else if cut.After(now) {
		return store.UsagePage{}, problem(422, "invalid_cutoff", "cutoff is in the future")
	}
	p, err := st.UsagePage(ctx, id, cut, offset, limit)
	return p, translate(err)
}
