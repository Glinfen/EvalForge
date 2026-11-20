package service

import (
	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/runner"
	"archive/zip"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
)

func TestScorePagesRecoveryAndCorruption(t *testing.T) {
	run := runner.RunV2{Owner: domain.Owner{Kind: "grade", ID: "grade"}, Grading: &runner.GradeInputV2{Trace: &domain.TraceRevision{ID: "trace"}}, InputSHA256: "fixed"}
	build := func(defect string) []byte {
		var b bytes.Buffer
		w := zip.NewWriter(&b)
		index := scoreIndex{Schema: runner.MetricPagesSchema, GradeID: "grade", TraceID: "trace", InputSHA256: "fixed", Count: 6}
		for n := range 6 {
			data := bytes.Repeat([]byte{byte('a' + n)}, 200<<10)
			name := fmt.Sprintf("scores-%06d.jsonl", n)
			p := scorePage{Name: name, Count: 1, SHA256: domain.SHA256(data)}
			index.Pages = append(index.Pages, p)
			if n == 4 {
				switch defect {
				case "missing":
					continue
				case "corrupt":
					data[0]++
				case "duplicate":
					name = "scores-000003.jsonl"
				}
			}
			dst, err := w.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Store})
			if err != nil {
				t.Fatal(err)
			}
			if _, err = dst.Write(data); err != nil {
				t.Fatal(err)
			}
		}
		dst, _ := w.CreateHeader(&zip.FileHeader{Name: "manifest.json", Method: zip.Store})
		json.NewEncoder(dst).Encode(index)
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		return b.Bytes()
	}
	data := build("")
	if len(data) <= domain.MaxProtocolBytes {
		t.Fatal("fixture too small")
	}
	stop := errors.New("interrupted")
	checkpoint := map[int]string{}
	stage := func(i int, p scorePage, b []byte) error {
		if v, ok := checkpoint[i]; ok && v != p.SHA256 {
			t.Fatal("checkpoint changed")
		}
		checkpoint[i] = p.SHA256
		return nil
	}
	_, err := scanScorePages(bytes.NewReader(data), int64(len(data)), run, func(i int, p scorePage, b []byte) error {
		if i == 3 {
			return stop
		}
		return stage(i, p, b)
	})
	if !errors.Is(err, stop) || len(checkpoint) != 3 {
		t.Fatal(err, checkpoint)
	}
	idx, err := scanScorePages(bytes.NewReader(data), int64(len(data)), run, stage)
	if err != nil || idx.Count != 6 || len(checkpoint) != 6 {
		t.Fatal(err, idx)
	}
	for _, f := range []string{"missing", "corrupt", "duplicate"} {
		t.Run(f, func(t *testing.T) {
			blob := build(f)
			_, err := scanScorePages(bytes.NewReader(blob), int64(len(blob)), run, func(int, scorePage, []byte) error { return nil })
			var p *Error
			if !errors.As(err, &p) || p.Code != "score_pages_invalid" {
				t.Fatal(err)
			}
		})
	}
}
