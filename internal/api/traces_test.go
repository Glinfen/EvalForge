package api_test

import (
	"context"
	"io"
	"strings"
	"testing"

	"agentcontrolplane/internal/artifacts"
	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/service"
)

type traceBackend struct {
	stubBackend
	closed bool
}
type closeReader struct {
	io.Reader
	closed *bool
}

func (r closeReader) Close() error { *r.closed = true; return nil }
func (b *traceBackend) ArtifactV2(context.Context, string) (artifacts.Download, error) {
	return artifacts.Download{ReadCloser: closeReader{strings.NewReader("evidence"), &b.closed}, Size: 8, SHA256: strings.Repeat("a", 64), Name: testID, ContentType: "application/octet-stream"}, nil
}
func (b *traceBackend) TraceEvents(context.Context, string, int64, int) (domain.TracePage, error) {
	return domain.TracePage{Items: []domain.TraceEvent{}, Sources: []domain.TraceOffset{}, MissingRanges: []domain.TraceGap{}, Completeness: "unavailable"}, nil
}
func (b *traceBackend) TraceRevisions(_ context.Context, _ string, include string) ([]domain.ListedTraceRevision, error) {
	return []domain.ListedTraceRevision{{TraceRevision: domain.TraceRevision{ID: include}, Current: true}}, nil
}
func (b *traceBackend) TraceNodes(context.Context, string, service.NodeQuery) (domain.TraceNodePage, error) {
	return domain.TraceNodePage{Items: []domain.TraceNode{}}, nil
}
func (b *traceBackend) TraceNode(_ context.Context, _ string, key string) (domain.TraceNode, error) {
	return domain.TraceNode{NodeKey: key}, nil
}
func TestTraceRoutesAuthenticationBoundsAndDownload(t *testing.T) {
	b := &traceBackend{}
	s := server(t, b)
	for _, path := range []string{"/api/v2/attempts/" + testID + "/events", "/api/v2/attempts/" + testID + "/trace-revisions", "/api/v2/trace-revisions/" + testID + "/nodes", "/api/v2/trace-revisions/" + testID + "/nodes/" + strings.Repeat("a", 64), "/api/v2/artifacts/" + testID} {
		if w := request(s, "GET", path, "", "", "", false); w.Code != 401 {
			t.Fatal(path, w.Code)
		}
		if w := request(s, "GET", path, "", "Bearer "+testToken, "", false); w.Code != 200 {
			t.Fatal(path, w.Code, w.Body.String())
		}
	}
	for _, query := range []string{"?limit=501", "?after=-1"} {
		if w := request(s, "GET", "/api/v2/attempts/"+testID+"/events"+query, "", "Bearer "+testToken, "", false); w.Code != 422 {
			t.Fatal(w.Code, w.Body.String())
		}
	}
	revisions := "/api/v2/attempts/" + testID + "/trace-revisions?include="
	if w := request(s, "GET", revisions+testID, "", "Bearer "+testToken, "", false); w.Code != 200 || !strings.Contains(w.Body.String(), testID) || !strings.Contains(w.Body.String(), `"current":true`) {
		t.Fatal(w.Code, w.Body.String())
	}
	if w := request(s, "GET", revisions+"invalid", "", "Bearer "+testToken, "", false); w.Code != 422 {
		t.Fatal(w.Code, w.Body.String())
	}
	w := request(s, "GET", "/api/v2/artifacts/"+testID, "", "Bearer "+testToken, "", false)
	if w.Body.String() != "evidence" || !b.closed || w.Header().Get("Content-Length") != "8" || w.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatal(w.Body.String(), w.Header(), b.closed)
	}
}
