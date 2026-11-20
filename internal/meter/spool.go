package meter

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/store"
	"github.com/google/uuid"
)

type ReceiptWriter func(context.Context, string, store.UsageEvidence) error
type sealedReceipt struct {
	ID       string              `json:"id"`
	Evidence store.UsageEvidence `json:"evidence"`
}

// Only sanitized counters and response IDs enter this volume. Rename publishes
// a complete receipt to the worker, including when the database is unavailable.
func Spool(dir string, write ReceiptWriter) ReceiptWriter {
	return func(ctx context.Context, id string, e store.UsageEvidence) error {
		b, err := json.Marshal(sealedReceipt{id, e})
		if err != nil {
			return err
		}
		f, err := os.CreateTemp(dir, ".writing-")
		if err != nil {
			return write(ctx, id, e)
		}
		tmp := f.Name()
		defer os.Remove(tmp)
		_, err = f.Write(b)
		if err == nil {
			err = f.Sync()
		}
		closeErr := f.Close()
		if err == nil {
			err = closeErr
		}
		dst := filepath.Join(dir, domain.SHA256(b)+".json")
		if err == nil {
			err = os.Rename(tmp, dst)
		}
		if err == nil && runtime.GOOS != "windows" {
			d, openErr := os.Open(dir)
			if openErr == nil {
				err = d.Sync()
				d.Close()
			} else {
				err = openErr
			}
		}
		if err != nil {
			return write(ctx, id, e)
		}
		if err = write(ctx, id, e); err != nil {
			return nil
		} // durable locally; River will re-apply it
		err = os.Remove(dst)
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
}
func Replay(ctx context.Context, dir string, write ReceiptWriter) error {
	files, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var firstErr error
	for _, f := range files {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !strings.HasSuffix(f.Name(), ".json") || !f.Type().IsRegular() {
			continue
		}
		if err := replayReceipt(ctx, dir, f.Name(), write); err != nil && !os.IsNotExist(err) && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func replayReceipt(ctx context.Context, dir, name string, write ReceiptWriter) error {
	path := filepath.Join(dir, name)
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var v sealedReceipt
	if domain.SHA256(b)+".json" != name || json.Unmarshal(b, &v) != nil || !domain.ValidID(v.ID) {
		quarantine := "quarantined-" + uuid.NewString() + ".invalid"
		if err := os.Rename(path, filepath.Join(dir, quarantine)); err != nil {
			return err
		}
		slog.Warn("quarantined invalid metering receipt", "file", quarantine)
		return nil
	}
	if err = write(ctx, v.ID, v.Evidence); err != nil {
		return err
	}
	return os.Remove(path)
}
