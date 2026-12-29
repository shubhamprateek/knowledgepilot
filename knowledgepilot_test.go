package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestExtractAndChunk(t *testing.T) {
	var buf bytes.Buffer
	z := zip.NewWriter(&buf)
	w, err := z.Create("word/document.xml")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = w.Write([]byte(`<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body><w:p><w:r><w:t>Synthetic</w:t></w:r><w:r><w:t> document.</w:t></w:r></w:p></w:body></w:document>`))
	if err = z.Close(); err != nil {
		t.Fatal(err)
	}
	p, err := extract(context.Background(), "test.docx", buf.Bytes())
	if err != nil || len(p) != 1 || p[0].Text != "Synthetic document." {
		t.Fatalf("%+v %v", p, err)
	}
	p, err = extract(context.Background(), "test.txt", []byte(strings.Repeat("alpha beta gamma ", 140)))
	if err != nil {
		t.Fatal(err)
	}
	c, err := chunkPages(p)
	if err != nil || len(c) < 2 {
		t.Fatalf("chunks %d %v", len(c), err)
	}
	for _, x := range c {
		if len([]rune(x.Text)) > 900 || x.Page != 1 {
			t.Fatal("bad chunk")
		}
	}
	for _, bad := range []struct {
		n string
		b []byte
	}{{"bad.docx", []byte("x")}, {"bad.pdf", []byte("x")}, {"bad.txt", []byte{0xff}}, {"scan.txt", []byte(" ")}} {
		if _, err = extract(context.Background(), bad.n, bad.b); err == nil {
			t.Fatalf("accepted %s", bad.n)
		}
	}
}
func syntheticPDF() []byte {
	stream := "BT /F1 12 Tf 50 740 Td (KnowledgePilot synthetic PDF) Tj ET"
	objects := []string{
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 4 0 R >> >> /Contents 5 0 R >>",
		"<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>",
		fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(stream), stream),
	}
	var b bytes.Buffer
	b.WriteString("%PDF-1.4\n")
	offsets := []int{}
	for i, o := range objects {
		offsets = append(offsets, b.Len())
		fmt.Fprintf(&b, "%d 0 obj\n%s\nendobj\n", i+1, o)
	}
	xref := b.Len()
	fmt.Fprintf(&b, "xref\n0 %d\n0000000000 65535 f \n", len(objects)+1)
	for _, o := range offsets {
		fmt.Fprintf(&b, "%010d 00000 n \n", o)
	}
	fmt.Fprintf(&b, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objects)+1, xref)
	return b.Bytes()
}
func TestPDFTextExtraction(t *testing.T) {
	if _, err := exec.LookPath("pdftotext"); err != nil {
		t.Skip("pdftotext unavailable")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	p, err := extract(ctx, "synthetic.pdf", syntheticPDF())
	if err != nil || len(p) != 1 || !strings.Contains(p[0].Text, "KnowledgePilot synthetic PDF") {
		t.Fatalf("%+v %v", p, err)
	}
}

type stubSearch struct {
	passages []Passage
	observed []int64
}

func (s *stubSearch) Search(_ context.Context, ids []int64, _ string, _ []float32) ([]Passage, error) {
	s.observed = append([]int64{}, ids...)
	return s.passages, nil
}

type scriptAI struct {
	MockAI
	replies []Message
	n       int
	history []Message
}

func (a *scriptAI) Chat(_ context.Context, m []Message, _ []Tool) (Message, error) {
	a.history = append([]Message{}, m...)
	if a.n >= len(a.replies) {
		return Message{}, errors.New("unexpected call")
	}
	r := a.replies[a.n]
	a.n++
	return r, nil
}
func TestAgentToolsAndCitations(t *testing.T) {
	s := &stubSearch{passages: []Passage{{ID: 12, DocumentID: 3, Name: "synthetic.txt", Page: 1, Text: "Synthetic answer."}}}
	a := &scriptAI{replies: []Message{{Calls: []ToolCall{{ID: "call1", Type: "function", Function: Function{Name: "read_passage", Arguments: `{"passage_id":12}`}}}}, {Content: `{"answer":"Synthetic answer.","citations":[12]}`}}}
	out, err := (Agent{a, s}).Ask(context.Background(), []int64{3}, "Synthetic?")
	if err != nil || out.Answer != "Synthetic answer." || len(out.Sources) != 1 || len(out.Trace) != 2 || a.n != 2 || s.observed[0] != 3 {
		t.Fatalf("%+v %v", out, err)
	}
	if a.history[len(a.history)-1].CallID != "call1" {
		t.Fatal("tool call ID lost")
	}
	a = &scriptAI{replies: []Message{{Content: `{"answer":"Invented.","citations":[999]}`}}}
	out, err = (Agent{a, s}).Ask(context.Background(), []int64{3}, "Synthetic?")
	if err != nil || len(out.Sources) != 0 || strings.Contains(out.Answer, "Invented") {
		t.Fatal("unverified citation accepted")
	}
	a = &scriptAI{replies: []Message{{Calls: []ToolCall{{ID: "call1", Type: "function", Function: Function{Name: "read_passage", Arguments: `{"passage_id":999}`}}}}, {Content: `{"answer":"Synthetic answer.","citations":[12]}`}}}
	_, err = (Agent{a, s}).Ask(context.Background(), []int64{3}, "Synthetic?")
	if err != nil || !strings.Contains(a.history[len(a.history)-1].Content, "tool failed") {
		t.Fatalf("unsafe tool read: %v", err)
	}
	s.passages = nil
	a = &scriptAI{}
	out, err = (Agent{a, s}).Ask(context.Background(), []int64{3}, "Synthetic?")
	if err != nil || a.n != 0 || len(out.Sources) != 0 {
		t.Fatal("no-evidence question reached the LLM")
	}
}

type stubLedger struct {
	err   error
	calls int
}

func (l *stubLedger) Reserve(_ context.Context, _ string, _ int64) error { l.calls++; return l.err }

type rtFunc func(*http.Request) (*http.Response, error)

func (r rtFunc) RoundTrip(req *http.Request) (*http.Response, error) { return r(req) }
func TestHostedGatewayFreeOnlyAndToolProtocol(t *testing.T) {
	ledger := &stubLedger{}
	a := newHostedAI("synthetic-groq-fixture", "synthetic-cf-fixture", strings.Repeat("a", 32), ledger)
	var requests int
	a.client.Transport = rtFunc(func(r *http.Request) (*http.Response, error) {
		requests++
		if r.URL.Scheme != "https" || r.Header.Get("Authorization") == "" {
			t.Fatal("unexpected request")
		}
		var response any
		switch r.URL.Host {
		case "api.groq.com":
			var req map[string]any
			if json.NewDecoder(r.Body).Decode(&req) != nil || req["model"] != "openai/gpt-oss-20b" || req["tools"] == nil {
				t.Fatal("wrong model request")
			}
			response = map[string]any{"choices": []any{map[string]any{"message": Message{Calls: []ToolCall{{ID: "test", Type: "function", Function: Function{Name: "read_passage", Arguments: `{"passage_id":12}`}}}}}}}
		case "api.cloudflare.com":
			v := make([]float32, dim)
			v[0] = 1
			response = map[string]any{"success": true, "result": map[string]any{"data": [][]float32{v}}}
		default:
			t.Fatal("unexpected provider endpoint")
		}
		b, _ := json.Marshal(response)
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(b)), Header: make(http.Header)}, nil
	})
	tool := schema("read_passage", "read", map[string]any{"passage_id": map[string]any{"type": "integer"}}, []string{"passage_id"})
	m, err := a.Chat(context.Background(), []Message{{Role: "user", Content: "Synthetic"}}, []Tool{tool})
	if err != nil || len(m.Calls) != 1 {
		t.Fatal(err)
	}
	if _, err = a.Embed(context.Background(), []string{"Synthetic"}, true); err != nil {
		t.Fatal(err)
	}
	ledger.err = errQuota
	if _, err = a.Chat(context.Background(), nil, nil); !errors.Is(err, errQuota) || requests != 2 || ledger.calls != 3 {
		t.Fatal("quota did not stop network request")
	}
}
func TestConfigDefaultAndRemoteProtection(t *testing.T) {
	for _, k := range []string{"PORT", "KP_LISTEN", "KP_AI_MODE", "KP_FREE_ACCOUNTS_CONFIRMED", "KP_ACCESS_TOKEN", "KP_ALLOWED_HOST", "KP_UI_ORIGIN", "GROQ_API_KEY", "CLOUDFLARE_API_TOKEN", "CLOUDFLARE_ACCOUNT_ID"} {
		t.Setenv(k, "")
	}
	t.Setenv("KP_DATABASE_URL", "postgres://test@127.0.0.1/local_demo?sslmode=disable")
	_, _, _, _, _, mode, err := config()
	if err != nil || mode != "mock" {
		t.Fatal("not mock by default", err)
	}
	t.Setenv("KP_AI_MODE", "hosted-free")
	if _, _, _, _, _, _, err = config(); err == nil {
		t.Fatal("hosted enabled without consent and credentials")
	}
	t.Setenv("KP_AI_MODE", "mock")
	t.Setenv("KP_LISTEN", "0.0.0.0:8080")
	if _, _, _, _, _, _, err = config(); err == nil {
		t.Fatal("unprotected remote accepted")
	}
	t.Setenv("KP_ACCESS_TOKEN", "synthetic-access-token-only")
	t.Setenv("KP_ALLOWED_HOST", "api.example.test")
	t.Setenv("KP_DATABASE_URL", "postgres://test@db.example.test/demo?sslmode=disable")
	if _, _, _, _, _, _, err = config(); err == nil {
		t.Fatal("unverified database TLS accepted")
	}
}

func TestPostgresIntegration(t *testing.T) {
	dsn := os.Getenv("KP_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("requires fresh disposable PostgreSQL + pgvector")
	}
	u, err := url.Parse(dsn)
	if err != nil || u.Hostname() != "127.0.0.1" || !strings.HasPrefix(u.Path, "/knowledgepilot_test_") {
		t.Fatal("disposable loopback database required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	s, err := openStore(ctx, dsn, MockAI{}.Profile())
	if err != nil {
		t.Fatal(err)
	}
	defer s.db.Close()
	if ds, err := s.List(ctx); err != nil || len(ds) != 0 {
		t.Fatalf("not an empty test database: %+v %v", ds, err)
	}
	a, _, err := s.Upload(ctx, "alpha.txt", []byte("Saturn is the sixth planet. Synthetic project alpha."))
	if err != nil {
		t.Fatal(err)
	}
	dupe, reused, err := s.Upload(ctx, "same.txt", []byte("Saturn is the sixth planet. Synthetic project alpha."))
	if err != nil || !reused || dupe.ID != a.ID {
		t.Fatal("idempotency", err)
	}
	b, _, err := s.Upload(ctx, "beta.txt", []byte("Saturn is a gas giant. Synthetic beta confidential fixture."))
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		j, ok, e := s.Claim(ctx)
		if e != nil || !ok {
			t.Fatalf("claim %v %v", ok, e)
		}
		if e = ingest(ctx, s, MockAI{}, j); e != nil {
			t.Fatal(e)
		}
	}
	out, err := (Agent{MockAI{}, s}).Ask(ctx, []int64{a.ID}, "Saturn planet")
	if err != nil || len(out.Sources) == 0 || out.Sources[0].DocumentID != a.ID || strings.Contains(out.Answer, "beta") {
		t.Fatalf("scope violation: %+v %v", out, err)
	}
	if err = s.Delete(ctx, b.ID); err != nil {
		t.Fatal(err)
	}
	out, err = (Agent{MockAI{}, s}).Ask(ctx, []int64{b.ID}, "Saturn")
	if err != nil || len(out.Sources) != 0 {
		t.Fatal("deleted source returned", err)
	}
	late, _, err := s.Upload(ctx, "lease.txt", []byte("Synthetic stale lease."))
	if err != nil {
		t.Fatal(err)
	}
	j, ok, err := s.Claim(ctx)
	if err != nil || !ok || j.ID != late.ID {
		t.Fatal("claim late", err)
	}
	if _, err = s.db.ExecContext(ctx, "UPDATE knowledgepilot.documents SET lease=clock_timestamp()-interval '1 second' WHERE id=$1", j.ID); err != nil {
		t.Fatal(err)
	}
	v, _ := MockAI{}.Embed(ctx, []string{"stale"}, false)
	if err = s.Complete(ctx, j, []Chunk{{Page: 1, Text: "stale", Vector: v[0]}}); !errors.Is(err, errStale) {
		t.Fatalf("late complete: %v", err)
	}
	if _, ok, err = s.Claim(ctx); err != nil || ok {
		t.Fatalf("expired lease not requeued with delay: %v %v", ok, err)
	}
	if err = s.Delete(ctx, late.ID); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	count := make(chan bool, 50)
	for range 50 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			e := s.Reserve(ctx, "chat", 1)
			if e != nil && !errors.Is(e, errQuota) {
				t.Errorf("reserve: %v", e)
			}
			count <- e == nil
		}()
	}
	wg.Wait()
	close(count)
	n := 0
	for ok := range count {
		if ok {
			n++
		}
	}
	if n != 40 {
		t.Fatalf("expected exactly 40 admitted calls, got %d", n)
	}
	handler := app{s: s, ai: MockAI{}, token: "synthetic-private-token-only", uiOrigin: "https://demo.example.test", allowedHost: "api.example.test", slots: make(chan struct{}, 2)}
	call := func(path, origin, token string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", "https://api.example.test"+path, nil)
		r.Header.Set("Origin", origin)
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}
	if w := call("/api/documents", "https://evil.example.test", "synthetic-private-token-only"); w.Code != 403 {
		t.Fatal("wrong origin accepted")
	}
	if w := call("/api/documents", "https://demo.example.test", ""); w.Code != 401 {
		t.Fatal("unauthenticated data exposed")
	}
	if w := call("/api/documents", "https://demo.example.test", "synthetic-private-token-only"); w.Code != 200 || w.Header().Get("Access-Control-Allow-Origin") != "https://demo.example.test" || strings.Contains(w.Body.String(), "sixth planet") {
		t.Fatal("authorized document metadata response invalid")
	}
}
