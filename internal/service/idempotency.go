package service

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"

	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/store"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

type Created struct {
	TaskID     string       `json:"task_id"`
	AttemptID  string       `json:"attempt_id"`
	State      domain.State `json:"state"`
	SourceKind string       `json:"source_kind"`
}
type AcceptedResponse[T any] struct {
	Status int
	Body   T
}
type CreatedResponse = AcceptedResponse[Created]

var idempotencyKey = regexp.MustCompile(`^[\x21-\x7e]{1,128}$`)

func replay[T any](record store.IdempotencyRecord, hash string) (AcceptedResponse[T], error) {
	if record.RequestSHA256 != hash {
		return AcceptedResponse[T]{}, problem(409, "idempotency_conflict", "Idempotency-Key was used with different input")
	}
	var body T
	if err := json.Unmarshal(record.Response, &body); err != nil {
		return AcceptedResponse[T]{}, problem(503, "dependency_unavailable", "stored response is unavailable")
	}
	return AcceptedResponse[T]{Status: record.ResponseStatus, Body: body}, nil
}

func (s *Service) idempotent(ctx context.Context, operation, key string, input any, work func(pgx.Tx) (Created, error)) (CreatedResponse, error) {
	return idempotent(s, ctx, operation, key, input, work)
}

// Success records are immutable. Contenders perform tentative writes, then the
// unique (operation,key) insert chooses the winner. A loser rolls back ALL its
// business/queue writes and reads the committed winner. Retry contenders that
// waited on the Task row also recheck the key before returning active_attempt.
func idempotent[T any](s *Service, ctx context.Context, operation, key string, input any, work func(pgx.Tx) (T, error), options ...pgx.TxOptions) (AcceptedResponse[T], error) {
	if !idempotencyKey.MatchString(key) {
		return AcceptedResponse[T]{}, problem(422, "invalid_idempotency_key", "Idempotency-Key must be 1-128 visible ASCII characters")
	}
	raw, err := domain.CanonicalJSON(input)
	if err != nil {
		return AcceptedResponse[T]{}, problem(422, "invalid_input", "invalid input")
	}
	hash := domain.SHA256(raw)
	reader := store.New(s.Pool)
	if record, err := reader.Idempotency(ctx, operation, key); err == nil {
		return replay[T](record, hash)
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return AcceptedResponse[T]{}, translate(err)
	}
	var txOptions pgx.TxOptions
	if len(options) > 0 {
		txOptions = options[0]
	}
	tx, err := s.Pool.BeginTx(ctx, txOptions)
	if err != nil {
		return AcceptedResponse[T]{}, translate(err)
	}
	defer tx.Rollback(context.Background())
	body, err := work(tx)
	if err == nil {
		data, marshalErr := json.Marshal(body)
		err = marshalErr
		if err == nil {
			err = store.New(tx).InsertIdempotency(ctx, store.IdempotencyRecord{Operation: operation, Key: key, RequestSHA256: hash, ResponseStatus: 202, Response: data})
		}
	}
	if err != nil {
		_ = tx.Rollback(ctx)
		var pgerr *pgconn.PgError
		if record, readErr := reader.Idempotency(ctx, operation, key); readErr == nil {
			return replay[T](record, hash)
		} else if !errors.Is(readErr, pgx.ErrNoRows) {
			return AcceptedResponse[T]{}, translate(readErr)
		}
		if errors.As(err, &pgerr) && pgerr.Code == "23505" {
			return AcceptedResponse[T]{}, problem(409, "conflict", "concurrent request conflicts with existing data")
		}
		return AcceptedResponse[T]{}, translate(err)
	}
	if err = tx.Commit(ctx); err != nil {
		return AcceptedResponse[T]{}, translate(err)
	}
	return AcceptedResponse[T]{Status: 202, Body: body}, nil
}
