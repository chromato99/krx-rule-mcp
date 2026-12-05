package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chromato99/krx-rule-mcp/internal/corpus"
	searchindex "github.com/chromato99/krx-rule-mcp/internal/index"
	mcpserver "github.com/chromato99/krx-rule-mcp/internal/mcp"
	"github.com/chromato99/krx-rule-mcp/internal/model"
	"github.com/chromato99/krx-rule-mcp/internal/security"
	"gopkg.in/yaml.v3"
)

func TestValidateExpectedGeneration(t *testing.T) {
	validBytes := sha256.Sum256([]byte("release"))
	valid := hex.EncodeToString(validBytes[:])
	for _, value := range []string{"", valid} {
		if err := validateExpectedGeneration(value); err != nil {
			t.Fatalf("validateExpectedGeneration(%q): %v", value, err)
		}
	}
	for _, value := range []string{"change-me", "ABCDEF" + valid[6:], valid[:63]} {
		if err := validateExpectedGeneration(value); err == nil {
			t.Fatalf("expected invalid generation %q to fail", value)
		}
	}
}

func TestSearchSlots(t *testing.T) {
	if searchSlots(0) != nil {
		t.Fatal("zero concurrency should leave the service-local limiter disabled")
	}
	if slots := searchSlots(3); cap(slots) != 3 {
		t.Fatalf("slot capacity = %d", cap(slots))
	}
}

func TestServingCorpusPolicy(t *testing.T) {
	current, _, err := searchindex.ReadCurrentGeneration(filepath.Join("..", "..", "index"))
	if err != nil {
		t.Fatal(err)
	}
	rule := model.Document{ID: "123", Language: model.LanguageKorean, DocumentType: model.DocumentTypeRule,
		SourceRequest: model.SourceRequestDescriptor{BookID: "123", StateHistoryID: "456"}}
	for _, tc := range []struct {
		name    string
		release string
		change  func(*model.Document)
		want    string
	}{
		{"checked-in current release", current.CorpusReleaseHash, nil, ""},
		{"different release even with matching edition pair", strings.Repeat("0", 64), nil, "approved corpus release"},
		{"Korean rule without collection record", current.CorpusReleaseHash, func(d *model.Document) { d.SourceRequest = model.SourceRequestDescriptor{} }, "edition"},
		{"English PDF has no portal POST record", current.CorpusReleaseHash, func(d *model.Document) {
			d.Language = model.LanguageEnglish
			d.SourceRequest = model.SourceRequestDescriptor{}
		}, ""},
		{"Korean notice is not a rule edition", current.CorpusReleaseHash, func(d *model.Document) {
			d.DocumentType = model.DocumentTypeNotice
			d.SourceRequest = model.SourceRequestDescriptor{}
		}, ""},
		{"refresh failed for document", current.CorpusReleaseHash, func(d *model.Document) { d.QualityCodes = []string{"stale_due_to_refresh_failure"} }, "refresh"},
		{"refresh failed for attachment", current.CorpusReleaseHash, func(d *model.Document) {
			d.Attachments = []model.Attachment{{ID: "att", QualityCodes: []string{"stale_due_to_refresh_failure"}}}
		}, "refresh"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := rule
			if tc.change != nil {
				tc.change(&doc)
			}
			err := validateServingCorpus(&searchindex.Repository{CorpusReleaseHash: tc.release, Documents: map[string]model.Document{doc.ID: doc}})
			if (tc.want == "" && err != nil) || (tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want))) {
				t.Fatalf("validateServingCorpus: got %v, want %q", err, tc.want)
			}
		})
	}
}

func TestLoadHTTPAuthConfig(t *testing.T) {
	tokenFile := filepath.Join(t.TempDir(), "bearer-tokens.yaml")
	tokenDigest := sha256.Sum256([]byte("test-token"))
	data := fmt.Sprintf(`version: 1
tokens:
  - id: test
    sha256: %s
    enabled: true
`, hex.EncodeToString(tokenDigest[:]))
	if err := os.WriteFile(tokenFile, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}

	required, err := loadHTTPAuthConfig("required", tokenFile)
	if err != nil {
		t.Fatal(err)
	}
	if required.Mode != security.AuthModeRequired || required.Registry.ActiveTokenCount() != 1 || required.Registry.Digest() == "" {
		t.Fatalf("required auth config = %#v", required)
	}

	disabled, err := loadHTTPAuthConfig("disabled", filepath.Join(t.TempDir(), "missing.yaml"))
	if err != nil {
		t.Fatalf("disabled auth read token file: %v", err)
	}
	if disabled.Mode != security.AuthModeDisabled || disabled.Registry != nil {
		t.Fatalf("disabled auth config = %#v", disabled)
	}

	for _, test := range []struct {
		name       string
		mode       string
		path       string
		wantSubstr string
	}{
		{name: "unknown mode", mode: "optional", path: tokenFile, wantSubstr: "auth mode"},
		{name: "missing required file", mode: "required", wantSubstr: "bearer token file is required"},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := loadHTTPAuthConfig(test.mode, test.path)
			if err == nil || !strings.Contains(err.Error(), test.wantSubstr) {
				t.Fatalf("error = %v, want substring %q", err, test.wantSubstr)
			}
		})
	}
}

func TestResolveVectorPolicy(t *testing.T) {
	tests := []struct {
		enabled bool
		policy  string
		force   bool
		want    bool
		wantErr bool
	}{
		{enabled: false, policy: "optional", want: false},
		{enabled: false, policy: "required", want: false},
		{enabled: true, policy: "optional", want: false},
		{enabled: true, policy: "required", want: true},
		{enabled: true, policy: "optional", force: true, want: true},
		{enabled: false, policy: "optional", force: true, wantErr: true},
		{enabled: true, policy: "unknown", wantErr: true},
	}
	for _, test := range tests {
		got, err := resolveVectorPolicy(test.enabled, test.policy, test.force)
		if (err != nil) != test.wantErr || got != test.want {
			t.Fatalf("resolveVectorPolicy(%v, %q, %v) = (%v, %v)", test.enabled, test.policy, test.force, got, err)
		}
	}
}

func TestGenerationWithoutVectorLoadsWhenDisabledAndFailsWhenRequired(t *testing.T) {
	dataRoot, indexDir := writeRuntimeTestCorpusAndIndex(t)
	repo, err := searchindex.LoadRepositoryGeneration(dataRoot, indexDir, searchindex.RepositoryLoadOptions{})
	if err != nil {
		t.Fatalf("load BM25-only generation: %v", err)
	}
	if repo.Engine.HasVectors() || len(repo.VectorIndexes) != 0 {
		t.Fatalf("BM25-only generation loaded vector state: %#v", repo.VectorIndexes)
	}
	if _, err := searchindex.LoadRepositoryGeneration(dataRoot, indexDir, searchindex.RepositoryLoadOptions{
		VectorEnabled: true,
		RequireVector: true,
	}); err == nil {
		t.Fatal("required vector mode accepted a generation without vectors")
	}
}

func TestReleaseGenerationBindsCanonicalDescriptor(t *testing.T) {
	dataRoot, indexDir := writeRuntimeTestCorpusAndIndex(t)
	repo, err := searchindex.LoadRepositoryGeneration(dataRoot, indexDir, searchindex.RepositoryLoadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	lexiconPath := filepath.Join("..", "..", "config", "domain-lexicon.yaml")
	_, lexiconDigest, err := searchindex.LoadDomainLexiconWithDigest(lexiconPath)
	if err != nil {
		t.Fatal(err)
	}
	first, descriptor, err := inspectArtifacts(repo, lexiconDigest, "bm25", 0, nil, 0, time.Minute, "sha256:image-a", "sha256:tei-a", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(repo.IndexPath); err != nil {
		t.Fatal(err)
	}
	second, _, err := inspectArtifacts(repo, lexiconDigest, "bm25", 0, nil, 0, time.Minute, "sha256:image-a", "sha256:tei-a", "")
	if err != nil {
		t.Fatal(err)
	}
	serverChanged, _, err := inspectArtifacts(repo, lexiconDigest, "bm25", 0, nil, 0, time.Minute, "sha256:image-b", "sha256:tei-a", "")
	if err != nil {
		t.Fatal(err)
	}
	teiChanged, _, err := inspectArtifacts(repo, lexiconDigest, "bm25", 0, nil, 0, time.Minute, "sha256:image-a", "sha256:tei-b", "")
	if err != nil {
		t.Fatal(err)
	}
	if first.ReleaseGeneration != second.ReleaseGeneration || first.ReleaseGeneration == serverChanged.ReleaseGeneration || first.ReleaseGeneration == teiChanged.ReleaseGeneration {
		t.Fatalf("release generation is not deterministic or runtime-image-bound: first=%s second=%s server_changed=%s tei_changed=%s", first.ReleaseGeneration, second.ReleaseGeneration, serverChanged.ReleaseGeneration, teiChanged.ReleaseGeneration)
	}
	reranker := identityReranker{model: "reranker", revision: "revision"}
	reranked, rerankedDescriptor, err := inspectArtifacts(repo, lexiconDigest, "bm25", 128, reranker, 20, time.Minute, "sha256:image-a", "sha256:tei-a", "sha256:reranker-a")
	if err != nil {
		t.Fatal(err)
	}
	rerankerChanged, _, err := inspectArtifacts(repo, lexiconDigest, "bm25", 128, reranker, 20, time.Minute, "sha256:image-a", "sha256:tei-a", "sha256:reranker-b")
	if err != nil {
		t.Fatal(err)
	}
	if reranked.ReleaseGeneration == first.ReleaseGeneration || reranked.ReleaseGeneration == rerankerChanged.ReleaseGeneration || rerankedDescriptor.Reranker == nil || rerankedDescriptor.RetrievalCandidateLimit != 128 {
		t.Fatalf("reranker identity is not release-bound: baseline=%s reranked=%#v changed=%s", first.ReleaseGeneration, rerankedDescriptor, rerankerChanged.ReleaseGeneration)
	}
	if descriptor.Schema != "krx-rule-mcp-release-v6" || descriptor.RetrievalPolicy != searchindex.RetrievalPolicyVersion || descriptor.SearchContract != mcpserver.SearchContractVersion || descriptor.CorpusReleaseHash == "" || descriptor.CorpusReleaseHash != repo.CorpusReleaseHash || descriptor.IndexSourceHash == "" || descriptor.IndexBuildHash == "" || descriptor.DomainLexiconDigest == "" || descriptor.RuntimeVectorMode != "bm25" || descriptor.ServerImageDigest != "sha256:image-a" || descriptor.TEIImageDigest != "sha256:tei-a" {
		t.Fatalf("canonical descriptor is incomplete: %#v", descriptor)
	}
}

type identityReranker struct {
	model    string
	revision string
}

func (r identityReranker) Rerank(_ context.Context, _ string, passages []string) ([]searchindex.RerankScore, error) {
	scores := make([]searchindex.RerankScore, len(passages))
	for index := range passages {
		scores[index] = searchindex.RerankScore{Index: index, Score: float64(index)}
	}
	return scores, nil
}

func (r identityReranker) RerankingInfo() (string, string) {
	return r.model, r.revision
}

func TestReadinessRequiresExpectedReleaseGeneration(t *testing.T) {
	repo := &searchindex.Repository{Documents: map[string]model.Document{"rule-1": {ID: "rule-1"}}}
	tokenFile := filepath.Join(t.TempDir(), "bearer-tokens.yaml")
	tokenDigest := sha256.Sum256([]byte("ready-token"))
	if err := os.WriteFile(tokenFile, []byte(fmt.Sprintf("version: 1\ntokens:\n  - id: ready\n    sha256: %s\n    enabled: true\n", hex.EncodeToString(tokenDigest[:]))), 0o600); err != nil {
		t.Fatal(err)
	}
	registry, err := security.LoadBearerTokenRegistry(tokenFile)
	if err != nil {
		t.Fatal(err)
	}
	config := httpRuntimeConfig{
		ExpectedGeneration: "expected",
		Artifacts:          artifactRuntime{ReleaseGeneration: "actual"},
		AuthMode:           security.AuthModeRequired,
		TokenRegistry:      registry,
	}
	recorder := httptest.NewRecorder()
	readinessHandler(config, repo).ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("mismatched readiness status = %d", recorder.Code)
	}
	config.ExpectedGeneration = "actual"
	recorder = httptest.NewRecorder()
	readinessHandler(config, repo).ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if recorder.Code != http.StatusOK ||
		!strings.Contains(recorder.Body.String(), "release_generation=actual") ||
		!strings.Contains(recorder.Body.String(), "auth_mode=required") ||
		!strings.Contains(recorder.Body.String(), "auth_registry_generation="+registry.Digest()) ||
		!strings.Contains(recorder.Body.String(), "active_bearer_tokens=1") {
		t.Fatalf("matching readiness response = %d %q", recorder.Code, recorder.Body.String())
	}
}

func TestReadinessReportsDisabledAuthentication(t *testing.T) {
	repo := &searchindex.Repository{Documents: map[string]model.Document{"rule-1": {ID: "rule-1"}}}
	config := httpRuntimeConfig{
		Artifacts: artifactRuntime{ReleaseGeneration: "actual"},
		AuthMode:  security.AuthModeDisabled,
	}
	recorder := httptest.NewRecorder()
	readinessHandler(config, repo).ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if recorder.Code != http.StatusOK ||
		!strings.Contains(recorder.Body.String(), "auth_mode=disabled") ||
		!strings.Contains(recorder.Body.String(), "auth_registry_generation=none") ||
		!strings.Contains(recorder.Body.String(), "active_bearer_tokens=0") {
		t.Fatalf("disabled auth readiness response = %d %q", recorder.Code, recorder.Body.String())
	}
}

func TestReadinessRequiredVectorValidatesLiveEmbedding(t *testing.T) {
	doc := model.Document{ID: "rule-1", Title: "규정", Body: "상장 규정", DocumentType: model.DocumentTypeRule, Searchable: boolPointer(true)}
	repo := &searchindex.Repository{
		Documents:      map[string]model.Document{doc.ID: doc},
		Engine:         searchindex.BuildWithAttachments([]model.Document{doc}, nil, map[string][]float64{"rule-1#0": {1, 0}}),
		VectorScope:    searchindex.VectorScopeFull,
		VectorCoverage: 1,
	}
	tests := []struct {
		name     string
		embedder searchindex.Embedder
		want     int
	}{
		{name: "missing embedder", want: http.StatusServiceUnavailable},
		{name: "connection failure", embedder: &readinessStubEmbedder{err: errors.New("connection refused"), dimensions: 2}, want: http.StatusServiceUnavailable},
		{name: "deadline", embedder: readinessDeadlineEmbedder{dimensions: 2}, want: http.StatusServiceUnavailable},
		{name: "invalid count", embedder: &readinessStubEmbedder{vectors: nil, dimensions: 2}, want: http.StatusServiceUnavailable},
		{name: "reported dimensions", embedder: &readinessStubEmbedder{vectors: [][]float64{{1, 0}}, dimensions: 3}, want: http.StatusServiceUnavailable},
		{name: "index dimensions", embedder: &readinessStubEmbedder{vectors: [][]float64{{1}}, dimensions: 1}, want: http.StatusServiceUnavailable},
		{name: "non finite", embedder: &readinessStubEmbedder{vectors: [][]float64{{math.NaN(), 0}}, dimensions: 2}, want: http.StatusServiceUnavailable},
		{name: "zero norm", embedder: &readinessStubEmbedder{vectors: [][]float64{{0, 0}}, dimensions: 2}, want: http.StatusServiceUnavailable},
		{name: "healthy", embedder: &readinessStubEmbedder{vectors: [][]float64{{1, 0}}, dimensions: 2}, want: http.StatusOK},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			config := httpRuntimeConfig{
				Artifacts:             artifactRuntime{ReleaseGeneration: "release"},
				VectorRequired:        true,
				Embedder:              test.embedder,
				ReadinessEmbedTimeout: 2 * time.Millisecond,
			}
			recorder := httptest.NewRecorder()
			readinessHandler(config, repo).ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/readyz", nil))
			if recorder.Code != test.want {
				t.Fatalf("readiness status = %d body=%q, want %d", recorder.Code, recorder.Body.String(), test.want)
			}
		})
	}
}

func TestReadinessRequiredVectorRecoversWithEmbeddingService(t *testing.T) {
	doc := model.Document{ID: "rule-1", Title: "규정", Body: "상장 규정", DocumentType: model.DocumentTypeRule, Searchable: boolPointer(true)}
	repo := &searchindex.Repository{
		Documents:      map[string]model.Document{doc.ID: doc},
		Engine:         searchindex.BuildWithAttachments([]model.Document{doc}, nil, map[string][]float64{"rule-1#0": {1, 0}}),
		VectorScope:    searchindex.VectorScopeFull,
		VectorCoverage: 1,
	}
	embedder := &readinessStubEmbedder{err: errors.New("temporarily unavailable"), dimensions: 2}
	handler := readinessHandler(httpRuntimeConfig{
		Artifacts:             artifactRuntime{ReleaseGeneration: "release"},
		VectorRequired:        true,
		Embedder:              embedder,
		ReadinessEmbedTimeout: time.Second,
	}, repo)

	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("unavailable embedding readiness = %d", recorder.Code)
	}
	embedder.err = nil
	embedder.vectors = [][]float64{{1, 0}}
	recorder = httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), "release_generation=release") {
		t.Fatalf("recovered embedding readiness = %d %q", recorder.Code, recorder.Body.String())
	}
}

func TestStatelessHTTPAcceptsIndependentInitializeAndToolRequests(t *testing.T) {
	repo := &searchindex.Repository{
		Documents:   map[string]model.Document{},
		Attachments: map[string]searchindex.AttachmentDocument{},
		Engine:      searchindex.BuildWithAttachments(nil, nil, nil),
	}
	server := mcpserver.NewServer(&mcpserver.Service{Repo: repo}, "test")
	handler := statelessMCPHandler(server, nil)
	post := func(body string) *httptest.ResponseRecorder {
		t.Helper()
		request := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Accept", "application/json, text/event-stream")
		request.Header.Set("MCP-Protocol-Version", "2025-11-25")
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)
		return recorder
	}
	initialized := post(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`)
	if initialized.Code != http.StatusOK || !strings.Contains(initialized.Body.String(), "not an authoritative") || !strings.Contains(initialized.Body.String(), "official KRX") {
		t.Fatalf("stateless initialize response = %d headers=%v body=%s", initialized.Code, initialized.Header(), initialized.Body.String())
	}
	called := post(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"list_categories","arguments":{}}}`)
	if called.Code != http.StatusOK || strings.Contains(strings.ToLower(called.Body.String()), "session") || !strings.Contains(called.Body.String(), "categories") {
		t.Fatalf("independent stateless tool response = %d body=%s", called.Code, called.Body.String())
	}
	var response struct {
		Result struct {
			Content           []json.RawMessage `json:"content"`
			StructuredContent json.RawMessage   `json:"structuredContent"`
		} `json:"result"`
	}
	if err := json.Unmarshal(called.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode JSON MCP response: %v; body=%s", err, called.Body.String())
	}
	if len(response.Result.Content) != 1 || len(response.Result.StructuredContent) == 0 {
		t.Fatalf("missing text/structured representation: %s", called.Body.String())
	}
	var block struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(response.Result.Content[0], &block); err != nil {
		t.Fatal(err)
	}
	if block.Type != "text" || block.Text != string(response.Result.StructuredContent) {
		t.Fatalf("text-only hosts receive different evidence: %s", called.Body.String())
	}
}

func TestResponseSizeLimitBoundsCompleteTypedMCPWireResponse(t *testing.T) {
	doc := model.Document{
		ID:           "rule-long",
		Title:        "긴 규정",
		SourceURL:    "https://example.test/rule",
		CollectedAt:  time.Now().UTC(),
		Language:     model.LanguageKorean,
		DocumentType: model.DocumentTypeRule,
		Body:         strings.Repeat("가", 4000),
	}
	repo := &searchindex.Repository{
		Documents:   map[string]model.Document{doc.ID: doc},
		Attachments: map[string]searchindex.AttachmentDocument{},
		Engine:      searchindex.BuildWithAttachments([]model.Document{doc}, nil, nil),
	}
	server := mcpserver.NewServer(&mcpserver.Service{Repo: repo, MaxToolOutputBytes: 64 << 10}, "test")
	const responseLimit = 1024
	handler := withResponseSizeLimit(responseLimit, statelessMCPHandler(server, nil))
	request := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"get_rule","arguments":{"id":"rule-long","max_chars":4000}}}`,
	))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json, text/event-stream")
	request.Header.Set("MCP-Protocol-Version", "2025-11-25")
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusInternalServerError {
		t.Fatalf("oversize typed MCP response status = %d body=%s", recorder.Code, recorder.Body.String())
	}
	if recorder.Body.Len() > responseLimit || !strings.Contains(recorder.Body.String(), "response size limit") {
		t.Fatalf("wire response was not safely bounded: bytes=%d body=%q", recorder.Body.Len(), recorder.Body.String())
	}
}

func TestResponseSizeLimitPreservesAllowedStatusBodyAndHeaders(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Test", "preserved")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte("within-limit"))
	})
	recorder := httptest.NewRecorder()
	withResponseSizeLimit(32, next).ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/mcp", nil))
	if recorder.Code != http.StatusCreated || recorder.Body.String() != "within-limit" || recorder.Header().Get("X-Test") != "preserved" {
		t.Fatalf("bounded response changed allowed output: status=%d headers=%v body=%q", recorder.Code, recorder.Header(), recorder.Body.String())
	}
}

type readinessStubEmbedder struct {
	vectors    [][]float64
	err        error
	dimensions int
}

func (e *readinessStubEmbedder) Embed(context.Context, []string) ([][]float64, error) {
	return e.vectors, e.err
}

func (e *readinessStubEmbedder) EmbeddingInfo() (string, int) {
	return "test", e.dimensions
}

type readinessDeadlineEmbedder struct {
	dimensions int
}

func (e readinessDeadlineEmbedder) Embed(ctx context.Context, _ []string) ([][]float64, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func (e readinessDeadlineEmbedder) EmbeddingInfo() (string, int) {
	return "test", e.dimensions
}

func writeRuntimeTestCorpusAndIndex(t *testing.T) (string, string) {
	t.Helper()
	root := t.TempDir()
	doc := model.Document{
		SchemaVersion:      2,
		ID:                 "rule-1",
		Title:              "상장규정",
		SourceURL:          "https://example.test/rule",
		CollectedAt:        time.Now().UTC(),
		BodyHash:           model.HashText("상장 심사"),
		ConversionStatus:   "converted",
		PreservationStatus: "preserved",
		Searchable:         boolPointer(true),
		QualityStatus:      "ok",
		Language:           model.LanguageKorean,
		DocumentType:       model.DocumentTypeRule,
		Body:               "상장 심사",
	}
	path := filepath.Join(root, "ko", "rules", model.Slug(doc.Title), "index.md")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	meta := doc
	meta.Body = ""
	var content bytes.Buffer
	content.WriteString("---\n")
	encoder := yaml.NewEncoder(&content)
	encoder.SetIndent(2)
	if err := encoder.Encode(meta); err != nil {
		t.Fatal(err)
	}
	if err := encoder.Close(); err != nil {
		t.Fatal(err)
	}
	content.WriteString("---\n\n")
	content.WriteString(strings.TrimSpace(doc.Body))
	content.WriteByte('\n')
	if err := os.WriteFile(path, content.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	indexSourceHash, err := corpus.IndexSourceHash([]model.Document{doc}, map[string]string{})
	if err != nil {
		t.Fatal(err)
	}
	metaJSON, err := json.Marshal(meta)
	if err != nil {
		t.Fatal(err)
	}
	var manifestDocument map[string]any
	if err := json.Unmarshal(metaJSON, &manifestDocument); err != nil {
		t.Fatal(err)
	}
	manifestDocument["path"] = filepath.ToSlash(strings.TrimPrefix(path, root+string(filepath.Separator)))
	manifest := map[string]any{
		"schema_version":    2,
		"version":           "test",
		"generated_at":      "2026-07-01T00:00:00Z",
		"source":            "test",
		"documents":         []any{manifestDocument},
		"attachment_log":    []any{},
		"index_source_hash": indexSourceHash,
		"release_profile": map[string]any{
			"version":             1,
			"default":             "strict",
			"allowed_failure_ids": []any{},
		},
	}
	releaseProjection := make(map[string]any, len(manifest)-1)
	for key, value := range manifest {
		if key != "generated_at" {
			releaseProjection[key] = value
		}
	}
	canonicalIdentity, err := json.Marshal(releaseProjection)
	if err != nil {
		t.Fatal(err)
	}
	manifest["release_hash"] = model.HashBytes(canonicalIdentity)
	manifestJSON, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "manifest.json"), manifestJSON, 0o644); err != nil {
		t.Fatal(err)
	}
	snapshot, _, err := searchindex.BuildReleaseSnapshot(root)
	if err != nil {
		t.Fatal(err)
	}
	indexDir := filepath.Join(t.TempDir(), "index")
	lock, err := searchindex.AcquireGenerationBuildLock(indexDir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lock.Publish(searchindex.GenerationBuild{Snapshot: snapshot}); err != nil {
		_ = lock.Close()
		t.Fatal(err)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	return root, indexDir
}

func boolPointer(value bool) *bool { return &value }
