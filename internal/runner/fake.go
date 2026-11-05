package runner

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"time"

	"agentcontrolplane/internal/domain"
	"github.com/google/uuid"
)

// Fake is a deterministic Go simulator, not the Python/Docker execution path.
// The exclusive marker is its one logical start. A wait is resumed from that
// timestamp after interruption; no process or model is launched on any delivery.
type Fake struct{ DataRoot string }
type fakeStart struct {
	TaskID, AttemptID, InputSHA256 string
	StartedAt                      time.Time
}

func (f *Fake) Stop(ctx context.Context, _ Execution) (bool, error) {
	return ctx.Err() == nil, ctx.Err()
}

func (f *Fake) EnsureResult(ctx context.Context, e Execution) (Result, error) {
	if e.Snapshot.SourceKind != "fake" {
		return Result{}, &PermanentError{Category: "runner_not_available"}
	}
	if !filepath.IsAbs(f.DataRoot) {
		return Result{}, errors.New("fake data root must be absolute")
	}
	root, err := os.OpenRoot(f.DataRoot)
	if err != nil {
		return Result{}, errors.New("fake data root unavailable")
	}
	defer root.Close()
	dir := e.Attempt.ID + "/output"
	if err = root.MkdirAll(dir, 0700); err != nil {
		return Result{}, errors.New("fake output directory unavailable")
	}
	if info, err := root.Lstat(e.Attempt.ID); err != nil || info.Mode()&os.ModeSymlink != 0 {
		return Result{}, errors.New("unsafe attempt directory")
	}
	if result, found, err := readResult(root, dir, e); found || err != nil {
		return result, err
	}
	marker := fakeStart{TaskID: e.Task.ID, AttemptID: e.Attempt.ID, InputSHA256: e.Task.InputSHA256, StartedAt: time.Now().UTC()}
	file, err := root.OpenFile(dir+"/started.json", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if errors.Is(err, os.ErrExist) {
		// Creation is exclusive; a concurrent writer may not yet have flushed.
		for i := 0; i < 10; i++ {
			data, readErr := readBounded(root, dir+"/started.json", 4096)
			err = readErr
			if err == nil {
				err = json.Unmarshal(data, &marker)
			}
			if err == nil {
				break
			}
			select {
			case <-ctx.Done():
				return Result{}, ctx.Err()
			case <-time.After(10 * time.Millisecond):
			}
		}
		if err != nil {
			return Result{}, errors.New("fake start marker unavailable")
		}
	} else if err != nil {
		return Result{}, errors.New("fake start marker unavailable")
	} else {
		data, _ := json.Marshal(marker)
		_, err = file.Write(data)
		if err == nil {
			err = file.Sync()
		}
		closeErr := file.Close()
		if err == nil {
			err = closeErr
		}
		if err == nil {
			err = syncDir(root, dir)
		}
		if err != nil {
			return Result{}, errors.New("fake start marker not durable")
		}
	}
	if marker.TaskID != e.Task.ID || marker.AttemptID != e.Attempt.ID || marker.InputSHA256 != e.Task.InputSHA256 || marker.StartedAt.IsZero() {
		return Result{}, &PermanentError{Category: "protocol_error"}
	}
	scenario, ok := e.Snapshot.Config.Scenarios[e.Task.CaseID]
	if !ok {
		return Result{}, &PermanentError{Category: "configuration_error"}
	}
	duration := 10 * time.Millisecond
	if scenario == "wait" {
		duration = time.Duration(e.Snapshot.Config.Budget.AgentSeconds) * time.Second
	}
	if remaining := time.Until(marker.StartedAt.Add(duration)); remaining > 0 {
		timer := time.NewTimer(remaining)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return Result{}, ctx.Err()
		case <-timer.C:
		}
	}
	if err = ctx.Err(); err != nil {
		return Result{}, err
	}
	r := Failure(e, "protocol_error")
	r.DurationMS = duration.Milliseconds()
	switch scenario {
	case "success", "test_failure":
		zero, one := 0, 1
		outcome, condition := "completed", "ended"
		r.State, r.Verdict, r.ErrorCategory = domain.Succeeded, domain.Passed, nil
		r.CLIExitCode, r.VerifierExitCode, r.AgentOutcome, r.RuntimeCondition = &zero, &zero, &outcome, &condition
		if scenario == "test_failure" {
			r.Verdict = domain.TestFailed
			r.VerifierExitCode = &one
		}
	case "protocol_error":
	case "crash":
		category := "agent_crash"
		r.ErrorCategory = &category
	case "wait":
		category := "agent_timeout"
		r.State = domain.TimedOut
		r.ErrorCategory = &category
	default:
		return Result{}, &PermanentError{Category: "configuration_error"}
	}
	contents := []struct {
		name string
		data []byte
	}{
		{"agent.json", []byte(`{"source_kind":"fake","fake_start_count":1,"cost_usd":null,"cost_status":"unknown"}`)},
		{"agent.stderr.log", []byte{}}, {"diff.patch", []byte{}},
		{"verifier.log", []byte("source_kind=fake: simulated result; no model or external process\n")},
	}
	for _, item := range contents {
		if err = atomicWrite(root, dir+"/"+item.name, item.data); err != nil {
			return Result{}, err
		}
		r.Artifacts = append(r.Artifacts, Artifact{Name: item.name, Size: int64(len(item.data)), SHA256: domain.SHA256(item.data)})
	}
	if err = r.Validate(e); err != nil {
		return Result{}, &PermanentError{Category: "protocol_error"}
	}
	data, err := json.Marshal(r)
	if err != nil {
		return Result{}, err
	}
	if err = atomicWrite(root, dir+"/result.json", data); err != nil {
		return Result{}, err
	}
	return r, nil
}

func readResult(root *os.Root, dir string, e Execution) (Result, bool, error) {
	var r Result
	data, err := readBounded(root, dir+"/result.json", 16*1024*1024)
	if errors.Is(err, os.ErrNotExist) {
		return r, false, nil
	}
	if err != nil {
		return r, true, err
	}
	if err = json.Unmarshal(data, &r); err != nil {
		return r, true, &PermanentError{Category: "protocol_error"}
	}
	if err = r.Validate(e); err != nil {
		return r, true, &PermanentError{Category: "protocol_error"}
	}
	for _, a := range r.Artifacts {
		data, err = readBounded(root, dir+"/"+a.Name, a.Size)
		if err != nil || int64(len(data)) != a.Size || domain.SHA256(data) != a.SHA256 {
			return r, true, &PermanentError{Category: "artifact_corrupt"}
		}
	}
	return r, true, nil
}

func readBounded(root *os.Root, name string, limit int64) ([]byte, error) {
	info, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > limit {
		return nil, errors.New("invalid bounded file")
	}
	file, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if int64(len(data)) > limit {
		return nil, errors.New("file exceeds limit")
	}
	return data, err
}

func atomicWrite(root *os.Root, name string, data []byte) error {
	tmp := filepath.ToSlash(filepath.Dir(name)) + "/.tmp-" + uuid.NewString()
	file, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	defer root.Remove(tmp)
	_, err = file.Write(data)
	if err == nil {
		err = file.Sync()
	}
	closeErr := file.Close()
	if err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err = root.Rename(tmp, name); err != nil {
		return err
	}
	return syncDir(root, filepath.ToSlash(filepath.Dir(name)))
}
func syncDir(root *os.Root, path string) error {
	dir, err := root.Open(path)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}
