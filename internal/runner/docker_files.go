package runner

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"
)

// The journal is outside the runner mounts. It survives a lost container and
// closes the gap before Python has flushed its own exclusive started.json.
type journal struct {
	TaskID      string    `json:"task_id"`
	AttemptID   string    `json:"attempt_id"`
	InputSHA256 string    `json:"input_sha256"`
	At          time.Time `json:"at"`
	Reason      string    `json:"reason,omitempty"`
}

func (d *Docker) root(e Execution) (*os.Root, error) {
	if _, err := NewExecution(e.Task, e.Attempt); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(d.DataRoot)
	if err != nil {
		return nil, errors.New("execution root unavailable")
	}
	for _, path := range []string{e.Attempt.ID, e.Attempt.ID + "/input", e.Attempt.ID + "/workspace", e.Attempt.ID + "/output"} {
		if err = root.MkdirAll(path, 0700); err != nil {
			root.Close()
			return nil, err
		}
		info, err := root.Lstat(path)
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			root.Close()
			return nil, errors.New("unsafe execution directory")
		}
	}
	return root, nil
}
func (d *Docker) prepare(e Execution) error {
	root, err := d.root(e)
	if err != nil {
		return err
	}
	defer root.Close()
	input := struct {
		ProtocolVersion string          `json:"protocol_version"`
		TaskID          string          `json:"task_id"`
		AttemptID       string          `json:"attempt_id"`
		InputSHA256     string          `json:"input_sha256"`
		Snapshot        json.RawMessage `json:"snapshot"`
	}{"1.0", e.Task.ID, e.Attempt.ID, e.Task.InputSHA256, e.Task.InputSnapshot}
	data, err := json.Marshal(input)
	if err != nil {
		return err
	}
	path := e.Attempt.ID + "/input/run.json"
	existing, err := readBounded(root, path, 16*1024*1024)
	if err == nil {
		if !bytes.Equal(existing, data) {
			return errors.New("immutable runner input changed")
		}
		return nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return atomicWrite(root, path, data)
}
func (d *Docker) journal(e Execution, name string) (*journal, error) {
	root, err := d.root(e)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	data, err := readBounded(root, e.Attempt.ID+"/"+name+".json", 4096)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var record journal
	if json.Unmarshal(data, &record) != nil || record.TaskID != e.Task.ID || record.AttemptID != e.Attempt.ID || record.InputSHA256 != e.Task.InputSHA256 || record.At.IsZero() {
		return nil, errors.New("invalid execution journal")
	}
	return &record, nil
}

// Called only inside the Attempt control guard; atomic publication also handles
// a killed controller without leaving a partially written ownership marker.
func (d *Docker) mark(e Execution, name, reason string) error {
	if record, err := d.journal(e, name); record != nil || err != nil {
		return err
	}
	root, err := d.root(e)
	if err != nil {
		return err
	}
	defer root.Close()
	data, _ := json.Marshal(journal{e.Task.ID, e.Attempt.ID, e.Task.InputSHA256, time.Now().UTC(), reason})
	return atomicWrite(root, e.Attempt.ID+"/"+name+".json", data)
}
func (d *Docker) started(e Execution) (bool, error) {
	if e.Attempt.LaunchRequestedAt != nil {
		return true, nil
	}
	record, err := d.journal(e, "launch")
	if err != nil || record != nil {
		return record != nil, err
	}
	root, err := d.root(e)
	if err != nil {
		return false, err
	}
	defer root.Close()
	_, err = root.Lstat(e.Attempt.ID + "/output/started.json")
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}
func (d *Docker) expired(e Execution) (bool, error) {
	if e.Attempt.LaunchRequestedAt != nil {
		return time.Since(*e.Attempt.LaunchRequestedAt) >= time.Duration(e.Snapshot.Config.Budget.HardSeconds)*time.Second, nil
	}
	record, err := d.journal(e, "launch")
	return record != nil && time.Since(record.At) >= time.Duration(e.Snapshot.Config.Budget.HardSeconds)*time.Second, err
}
func (d *Docker) host(e Execution, part string) string {
	return filepath.Join(d.HostDataRoot, e.Attempt.ID, part)
}
