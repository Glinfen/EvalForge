package store

import (
	"context"
	"encoding/json"
)

type IdempotencyRecord struct {
	Operation, Key, RequestSHA256 string
	ResponseStatus                int
	Response                      json.RawMessage
}

func (s *Store) Idempotency(ctx context.Context, operation, key string) (IdempotencyRecord, error) {
	r := IdempotencyRecord{Operation: operation, Key: key}
	err := s.db.QueryRow(ctx, `SELECT request_sha256,response_status,response_json FROM api_idempotency WHERE operation=$1 AND key=$2`, operation, key).Scan(&r.RequestSHA256, &r.ResponseStatus, &r.Response)
	return r, err
}

// Use a Store bound to the business transaction; never persist before commit.
func (s *Store) InsertIdempotency(ctx context.Context, r IdempotencyRecord) error {
	_, err := s.db.Exec(ctx, `INSERT INTO api_idempotency(operation,key,request_sha256,response_status,response_json) VALUES($1,$2,$3,$4,$5)`, r.Operation, r.Key, r.RequestSHA256, r.ResponseStatus, r.Response)
	return err
}
