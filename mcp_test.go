package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeGitHub is an httptest GitHub API: /users/<handle>/gists and /gists/<id>,
// with per-gist ETags and If-None-Match → 304.
type fakeGitHub struct {
	mu     sync.Mutex
	handle string
	gists  map[string]map[string]string // id -> filename -> content
	order  []string
	hits   int
	cond   int // conditional (304) hits
}

func newFakeGitHub(handle string, gists map[string]map[string]string) *fakeGitHub {
	order := make([]string, 0, len(gists))
	for id := range gists {
		order = append(order, id)
	}
	return &fakeGitHub{handle: handle, gists: gists, order: order}
}

func (f *fakeGitHub) set(id, filename, content string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.gists[id]; !ok {
		f.order = append(f.order, id)
	}
	if f.gists[id] == nil {
		f.gists[id] = map[string]string{}
	}
	f.gists[id][filename] = content
}

func (f *fakeGitHub) etag(id string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	h := sha256.New()
	for name, content := range f.gists[id] {
		h.Write([]byte(name))
		h.Write([]byte{0})
		h.Write([]byte(content))
		h.Write([]byte{0})
	}
	return fmt.Sprintf("W/\"%s\"", hex.EncodeToString(h.Sum(nil))[:16])
}

func (f *fakeGitHub) doc(id string) map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	files := map[string]any{}
	for name, content := range f.gists[id] {
		files[name] = map[string]any{"filename": name, "content": content, "truncated": false}
	}
	return map[string]any{"id": id, "files": files, "updated_at": "2026-12-01T00:00:00Z"}
}

func (f *fakeGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.hits++
	f.mu.Unlock()
	var id string
	switch {
	case strings.HasPrefix(r.URL.Path, "/users/"):
		rest := strings.TrimPrefix(r.URL.Path, "/users/")
		handle := strings.SplitN(rest, "/", 2)[0]
		if handle != f.handle {
			http.NotFound(w, r)
			return
		}
		f.mu.Lock()
		h := sha256.New()
		list := []any{}
		for _, gid := range f.order {
			for name, content := range f.gists[gid] {
				h.Write([]byte(gid))
				h.Write([]byte(name))
				h.Write([]byte(content))
			}
			list = append(list, f.docLocked(gid))
		}
		f.mu.Unlock()
		etag := fmt.Sprintf("W/\"%s\"", hex.EncodeToString(h.Sum(nil))[:16])
		w.Header().Set("ETag", etag)
		if r.Header.Get("If-None-Match") == etag {
			f.mu.Lock()
			f.cond++
			f.mu.Unlock()
			w.WriteHeader(http.StatusNotModified)
			return
		}
		_ = json.NewEncoder(w).Encode(list)
		return
	case strings.HasPrefix(r.URL.Path, "/gists/"):
		id = strings.TrimPrefix(r.URL.Path, "/gists/")
		f.mu.Lock()
		_, ok := f.gists[id]
		f.mu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
	default:
		http.NotFound(w, r)
		return
	}
	etag := f.etag(id)
	w.Header().Set("ETag", etag)
	if r.Header.Get("If-None-Match") == etag {
		f.mu.Lock()
		f.cond++
		f.mu.Unlock()
		w.WriteHeader(http.StatusNotModified)
		return
	}
	_ = json.NewEncoder(w).Encode(f.doc(id))
}

// docLocked is doc() assuming f.mu is already held.
func (f *fakeGitHub) docLocked(id string) map[string]any {
	files := map[string]any{}
	for name, content := range f.gists[id] {
		files[name] = map[string]any{"filename": name, "content": content, "truncated": false}
	}
	return map[string]any{"id": id, "files": files, "updated_at": "2026-12-01T00:00:00Z"}
}

// withFakeGitHub points githubAPIBase at a fake GitHub API and resets the
// gist cache; the returned func restores everything.
func withFakeGitHub(t *testing.T, handle string, gists map[string]map[string]string) (*fakeGitHub, func()) {
	t.Helper()
	f := newFakeGitHub(handle, gists)
	srv := httptest.NewServer(f)
	oldBase, oldTTL := githubAPIBase, gistTTL
	githubAPIBase = srv.URL
	resetGistCacheForTest()
	t.Cleanup(func() {
		githubAPIBase, gistTTL = oldBase, oldTTL
		srv.Close()
		resetGistCacheForTest()
	})
	return f, func() { githubAPIBase, gistTTL = oldBase, oldTTL; srv.Close(); resetGistCacheForTest() }
}

// jsonResumeSample is the JSON Resume (jsonresume.org) shape: basics.*, work[]
// with position/highlights, skills[] as objects. A live caller sent this shape
// with basics.image + basics.signature set; the flat parser rejected it (skills
// objects into []string) and the old error mapping turned the failure into
// JSON-RPC "method not found".
const jsonResumeSample = `{
  "basics": {
    "name": "Matt Ji",
    "label": "Systems and Security Engineer",
    "email": "matt@example.com",
    "url": "https://www.bountystash.com",
    "summary": "Engineer and risk analyst.",
    "image": "https://res.cloudinary.com/de1eajx01/image/upload/v1765739348/lu7yx5irrcpfmisnhfzi.svg",
    "signature": "https://res.cloudinary.com/de1eajx01/image/upload/v1765739484/qa7exxxy8xvzzkmjgyxn.png",
    "profiles": [
      {"network": "GitHub", "url": "https://github.com/shaoyanji", "username": "shaoyanji"},
      {"network": "LinkedIn", "url": "https://linkedin.com/in/mattji", "username": "mattji"}
    ]
  },
  "work": [
    {"name": "Acme", "position": "Software Engineer", "startDate": "2021-01-01", "endDate": "2025-08-19",
     "highlights": ["Built Go microservices on Kubernetes", "Designed gRPC APIs"]}
  ],
  "education": [
    {"institution": "University of Freiburg", "studyType": "Master of Science", "area": "Renewable Energy Management",
     "startDate": "2011-11-01", "endDate": "2014-02-01"}
  ],
  "skills": [
    {"name": "Backend", "keywords": ["Go", "Kubernetes", "gRPC"]},
    {"name": "Data", "keywords": ["PostgreSQL", "Terraform"]}
  ],
  "languages": [{"language": "English", "fluency": "Native speaker"}]
}`

// jsonResumeVariant returns the sample with the given keys removed from basics.
func jsonResumeVariant(t *testing.T, drop ...string) string {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(jsonResumeSample), &m); err != nil {
		t.Fatal(err)
	}
	b := m["basics"].(map[string]any)
	for _, k := range drop {
		delete(b, k)
	}
	out, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

// withTempArtifacts points the package-level artifact settings at a temp dir
// (and clears publicURL) for the duration of a test.
func withTempArtifacts(t *testing.T) func() {
	t.Helper()
	oldDir, oldURL := artifactsDir, publicURL
	artifactsDir, publicURL = t.TempDir(), ""
	return func() { artifactsDir, publicURL = oldDir, oldURL }
}

// Valid JSON Resume payload (with the external image/signature URLs) compiles
// end-to-end: text out, and an audited PDF link when typst is available.
func TestCompileResumeJSONResumeShapeEndToEnd(t *testing.T) {
	defer withTempArtifacts(t)()
	out, err := compileResume(CompileInput{
		JobDescription: "Senior Go engineer. Kubernetes, gRPC, PostgreSQL, Terraform.",
		ResumeJSON:     jsonResumeSample,
	})
	if err != nil {
		t.Fatalf("compileResume(JSON Resume): %v", err)
	}
	if !strings.Contains(out.Resume, "Matt Ji") {
		t.Errorf("resume missing name: %q", out.Resume[:min(len(out.Resume), 200)])
	}
	for _, want := range []string{"Acme", "Kubernetes", "PostgreSQL", "Terraform"} {
		if !strings.Contains(out.Resume, want) {
			t.Errorf("resume missing %q", want)
		}
	}
	if !strings.Contains(out.CoverLetter, "Matt Ji") {
		t.Errorf("cover letter missing name")
	}
	// The optional external image is skipped with a warning; the pinned on-file
	// signature is embedded in the formal cover letter (never fetched).
	if len(out.Warnings) != 1 || !strings.Contains(out.Warnings[0], "basics.image skipped") {
		t.Errorf("warnings = %v, want one basics.image-skipped warning", out.Warnings)
	}
	if out.CoverLetterFormat != "formal" || !out.SignatureRendered || out.SignatureSHA256 != signatureSHA {
		t.Errorf("cover provenance = format %q rendered %v sha %q, want formal/true/%s",
			out.CoverLetterFormat, out.SignatureRendered, out.SignatureSHA256, signatureSHA[:12])
	}
	if out.PDFError != "" {
		if strings.Contains(out.PDFError, "typst not installed") {
			t.Skipf("typst not installed on this host; skipping PDF assertions (%s)", out.PDFError)
		}
		t.Fatalf("pdf_error: %s", out.PDFError)
	}
	if !strings.HasSuffix(out.ResumePDF, "-resume.pdf") {
		t.Errorf("resume_pdf = %q, want a *-resume.pdf link", out.ResumePDF)
	}
	if !strings.HasSuffix(out.CoverLetterPDF, "-cover.pdf") {
		t.Errorf("cover_letter_pdf = %q, want a *-cover.pdf link", out.CoverLetterPDF)
	}
}

// The same payload without basics.image / basics.signature compiles without
// the image warning and warns that no signature was invented for the letter.
func TestCompileResumeWithoutOptionalAssets(t *testing.T) {
	defer withTempArtifacts(t)()
	out, err := compileResume(CompileInput{
		JobDescription: "Senior Go engineer. Kubernetes, gRPC, PostgreSQL, Terraform.",
		ResumeJSON:     jsonResumeVariant(t, "image", "signature"),
	})
	if err != nil {
		t.Fatalf("compileResume(no assets): %v", err)
	}
	if len(out.Warnings) != 1 || !strings.Contains(out.Warnings[0], "basics.signature absent") {
		t.Errorf("warnings = %v, want one basics.signature-absent warning", out.Warnings)
	}
	if out.SignatureRendered {
		t.Errorf("signature_rendered = true without basics.signature")
	}
	if !strings.Contains(out.Resume, "Matt Ji") {
		t.Errorf("resume missing name")
	}
	if out.PDFError != "" && !strings.Contains(out.PDFError, "typst not installed") {
		t.Fatalf("pdf_error: %s", out.PDFError)
	}
}

// An unreachable / blocked external image URL must be skipped, not fail the call.
func TestCompileResumeUnreachableImageURLIsSkipped(t *testing.T) {
	defer withTempArtifacts(t)()
	raw := jsonResumeVariant(t, "image", "signature")
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatal(err)
	}
	m["basics"].(map[string]any)["image"] = "http://127.0.0.1:1/blocked.png"
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(m); err != nil {
		t.Fatal(err)
	}
	out, err := compileResume(CompileInput{
		JobDescription: "Senior Go engineer. Kubernetes, gRPC.",
		ResumeJSON:     b.String(),
	})
	if err != nil {
		t.Fatalf("unreachable image must not fail the compile: %v", err)
	}
	joined := strings.Join(out.Warnings, " | ")
	if !strings.Contains(joined, "basics.image skipped") || strings.Contains(joined, "basics.signature skipped") {
		t.Errorf("warnings = %v, want only the basics.image-skipped warning", out.Warnings)
	}
	if strings.Contains(joined, "basics.signature absent") == false {
		t.Errorf("warnings = %v, want the signature-absent warning", out.Warnings)
	}
	if !strings.Contains(out.Resume, "Matt Ji") {
		t.Errorf("resume missing name")
	}
}

// A tool failure (bad resume_json) is an MCP tool error result, never JSON-RPC
// "method not found". An unknown method is still -32601.
func TestToolsCallErrorIsNotMethodNotFound(t *testing.T) {
	params := json.RawMessage(`{"name":"compile_resume","arguments":{"job_description":"x","resume_json":"not json"}}`)
	res, rerr := handle("tools/call", params)
	if rerr != nil {
		t.Fatalf("tools/call returned JSON-RPC error %v; a bad payload is a tool error (isError), not a protocol error", rerr)
	}
	m, ok := res.(map[string]any)
	if !ok {
		t.Fatalf("tools/call result is %T, want map", res)
	}
	if m["isError"] != true {
		t.Errorf("isError = %v, want true for a bad resume_json", m["isError"])
	}
	if _, rerr := handle("nope/nope", nil); rerr == nil {
		t.Errorf("unknown method must return a JSON-RPC error")
	} else if code, _ := rerr["code"].(int); code != -32601 {
		t.Errorf("unknown method code = %v, want -32601", rerr["code"])
	}
}

// HTTP protocol: initialize answers (echoing a supported protocolVersion),
// notifications/initialized is 202 with no body, tools/list has compile_resume,
// and a JSON Resume tools/call succeeds end-to-end.
func TestHTTPProtocolWithJSONResume(t *testing.T) {
	defer withTempArtifacts(t)()
	srv := httptest.NewServer(newMux())
	defer srv.Close()

	post := func(body string) (*http.Response, []byte) {
		t.Helper()
		resp, err := http.Post(srv.URL+"/", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatalf("POST: %v", err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp, b
	}

	resp, body := post(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`)
	if resp.StatusCode != 200 {
		t.Fatalf("initialize status = %d", resp.StatusCode)
	}
	var initRes struct {
		Result struct {
			ProtocolVersion string `json:"protocolVersion"`
		} `json:"result"`
	}
	if err := json.Unmarshal(body, &initRes); err != nil {
		t.Fatalf("initialize: %v: %s", err, body)
	}
	if initRes.Result.ProtocolVersion != "2025-06-18" {
		t.Errorf("protocolVersion = %q, want echo of 2025-06-18", initRes.Result.ProtocolVersion)
	}

	// The notification must not be answered with -32601 (it takes no response).
	resp, body = post(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	if resp.StatusCode != http.StatusAccepted {
		t.Errorf("notifications/initialized status = %d, want 202 (body %q)", resp.StatusCode, body)
	}
	if len(body) != 0 {
		t.Errorf("notifications/initialized body = %q, want empty", body)
	}

	resp, body = post(`{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`)
	if resp.StatusCode != 200 || !strings.Contains(string(body), "compile_resume") {
		t.Errorf("tools/list: status %d body %.200s", resp.StatusCode, body)
	}

	args, _ := json.Marshal(map[string]any{
		"job_description": "Senior Go engineer. Kubernetes, gRPC, PostgreSQL, Terraform.",
		"resume_json":     jsonResumeVariant(t, "image", "signature"),
	})
	call, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 3, "method": "tools/call",
		"params": map[string]any{"name": "compile_resume", "arguments": json.RawMessage(args)},
	})
	resp, body = post(string(call))
	if resp.StatusCode != 200 {
		t.Fatalf("tools/call status = %d: %.300s", resp.StatusCode, body)
	}
	var callRes struct {
		Error  map[string]any `json:"error"`
		Result struct {
			IsError bool `json:"isError"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if err := json.Unmarshal(body, &callRes); err != nil {
		t.Fatalf("tools/call response: %v: %.300s", err, body)
	}
	if callRes.Error != nil {
		t.Fatalf("tools/call JSON-RPC error: %v", callRes.Error)
	}
	if callRes.Result.IsError {
		t.Fatalf("tools/call isError: %.400s", callRes.Result.Content)
	}
	if len(callRes.Result.Content) == 0 {
		t.Fatalf("tools/call returned no content")
	}
	var out CompileOutput
	if err := json.Unmarshal([]byte(callRes.Result.Content[0].Text), &out); err != nil {
		t.Fatalf("tool text is not CompileOutput: %v", err)
	}
	if !strings.Contains(out.Resume, "Matt Ji") {
		t.Errorf("resume missing name")
	}
	if out.PDFError != "" && !strings.Contains(out.PDFError, "typst not installed") {
		t.Errorf("pdf_error: %s", out.PDFError)
	}
}

// An HTTP tools/call with a broken resume_json returns a tool error result
// (isError) with HTTP 200 — not {"error":{"code":-32601,"message":"method not
// found"}}, which is what a live caller saw.
func TestHTTPBadResumeIsIsErrorNotMethodNotFound(t *testing.T) {
	defer withTempArtifacts(t)()
	srv := httptest.NewServer(newMux())
	defer srv.Close()

	call := `{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"compile_resume","arguments":{"job_description":"x","resume_json":"not json"}}}`
	resp, err := http.Post(srv.URL+"/", "application/json", strings.NewReader(call))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if strings.Contains(string(body), "method not found") {
		t.Fatalf("bad payload came back as method not found: %s", body)
	}
	var res struct {
		Result struct {
			IsError bool `json:"isError"`
		} `json:"result"`
	}
	if err := json.Unmarshal(body, &res); err != nil {
		t.Fatalf("response: %v: %s", err, body)
	}
	if !res.Result.IsError {
		t.Errorf("isError = false, want true: %s", body)
	}
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// cv.typ draws only the first six projects; the ATS read-back must not demand
// names the template never renders. A JSON Resume with 10 projects failed the
// audit on the 7th name ("kelly-svg") and lost its PDF link.
func TestRecordStringsMirrorsProjectCap(t *testing.T) {
	var d cvDoc
	for i := 0; i < 10; i++ {
		d.Projects = append(d.Projects, cvProject{Name: "proj" + string(rune('a'+i))})
	}
	got := map[string]bool{}
	for _, s := range recordStrings(d) {
		got[s] = true
	}
	for i := 0; i < 6; i++ {
		if !got["proj"+string(rune('a'+i))] {
			t.Errorf("recordStrings missing rendered project %d", i)
		}
	}
	for i := 6; i < 10; i++ {
		if got["proj"+string(rune('a'+i))] {
			t.Errorf("recordStrings demands unrendered project %d (template slices to 6)", i)
		}
	}
}

// A payload that mixes flat-shape work fields (title/company/start/end/bullets)
// into the JSON Resume envelope used to render a blank Experience section (the
// JSON Resume mapper only read name/position/startDate/endDate/highlights).
// Aliases must map: "experience" for "work", title/company, string skills, etc.
func TestJSONResumeAliasFieldsMap(t *testing.T) {
	raw := `{"basics":{"name":"Matt Ji","label":"Engineer","email":"m@x.com","summary":"s"},
	"experience":[{"title":"Founder","company":"Bountystash","start":"2020-06","end":"2025-08","bullets":["Built things"]}],
	"skills":["Go","Kubernetes"],
	"education":[{"school":"State","degree":"BS CS","year":"2019"}],
	"projects":[{"title":"Thing","summary":"A thing","start":"2024-01"}]}`
	r, err := parseResume(raw)
	if err != nil {
		t.Fatalf("parseResume: %v", err)
	}
	if len(r.Work) != 1 || r.Work[0].Title != "Founder" || r.Work[0].Company != "Bountystash" {
		t.Fatalf("work = %+v, want Founder at Bountystash", r.Work)
	}
	if len(r.Work[0].Bullets) != 1 || r.Work[0].Bullets[0] != "Built things" {
		t.Errorf("bullets = %v", r.Work[0].Bullets)
	}
	if len(r.Skills) != 2 || r.Skills[0] != "Go" {
		t.Errorf("skills = %v, want [Go Kubernetes]", r.Skills)
	}
	if len(r.Education) != 1 || r.Education[0].Institution != "State" || r.Education[0].Degree != "BS CS" {
		t.Errorf("education = %+v", r.Education)
	}
	if len(r.Projects) != 1 || r.Projects[0].Name != "Thing" {
		t.Errorf("projects = %+v", r.Projects)
	}
	// The rendered cv record must carry the experience through.
	d, err := buildCVJSON(r, "senior go engineer")
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Work) != 1 || d.Work[0].Title != "Bountystash" || d.Work[0].Role != "Founder" {
		t.Errorf("cvDoc work = %+v", d.Work)
	}
}

// The artifact cache key must change with the build version: otherwise a fixed
// compiler keeps serving the stale PDF rendered by the older build for the same
// (job_description, resume_json) input.
func TestContentKeyIncludesVersion(t *testing.T) {
	in := CompileInput{JobDescription: "jd", ResumeJSON: "r"}
	old := version
	a := contentKey(in)
	version = old + "-next"
	b := contentKey(in)
	version = old
	if a == b {
		t.Errorf("contentKey did not change with version (%s); cache would serve a stale artifact", a)
	}
}

// A payload without work/skills must say so in the warnings instead of silently
// producing a CV with empty Experience/Skills sections.
func TestEmptySectionsWarn(t *testing.T) {
	defer withTempArtifacts(t)()
	raw := `{"basics":{"name":"Matt Ji","label":"Engineer","summary":"s"},
	"education":[{"institution":"State","studyType":"BS","area":"CS","startDate":"2006","endDate":"2010"}],
	"projects":[{"name":"Thing","description":"d","startDate":"2024-01"}]}`
	out, err := compileResume(CompileInput{JobDescription: "senior go engineer", ResumeJSON: raw})
	if err != nil {
		t.Fatalf("compileResume: %v", err)
	}
	joined := strings.Join(out.Warnings, " | ")
	if !strings.Contains(joined, "no work/experience entries") {
		t.Errorf("warnings = %v, want a missing-work warning", out.Warnings)
	}
	if !strings.Contains(joined, "no skills entries") {
		t.Errorf("warnings = %v, want a missing-skills warning", out.Warnings)
	}
}

// A caller (e.g. Gemini's MCP connector) should be able to compile with only a
// job_description: resume_json is optional and falls back to the default resume.
func TestCompileResumeByGitHubHandle(t *testing.T) {
	defer withTempArtifacts(t)()
	withFakeGitHub(t, "octocat", map[string]map[string]string{"g1": {"resume.json": jsonResumeSample}})
	res, rerr := handle("tools/call", json.RawMessage(`{"name":"compile_resume","arguments":{"github_handle":"octocat","job_description":"Senior Go engineer. Kubernetes, gRPC, PostgreSQL, Terraform."}}`))
	if rerr != nil {
		t.Fatalf("rpc error: %v", rerr)
	}
	m := res.(map[string]any)
	if m["isError"] == true {
		t.Fatalf("isError: %v", m["content"])
	}
	var out CompileOutput
	if err := json.Unmarshal([]byte(m["content"].([]map[string]string)[0]["text"]), &out); err != nil {
		t.Fatalf("tool text: %v", err)
	}
	if !strings.Contains(out.Resume, "Matt Ji") || !strings.Contains(out.Resume, "Acme") {
		t.Errorf("gist resume not compiled: %.200s", out.Resume)
	}
	if out.SourceType != "gist" || out.SourceGistID != "g1" {
		t.Errorf("source = type:%q gist:%q, want gist/g1", out.SourceType, out.SourceGistID)
	}
	if out.SourceSHA256 != sha256Hex(jsonResumeSample) {
		t.Errorf("source_sha256 = %q, want sha of the gist content", out.SourceSHA256)
	}
	if out.FetchedAt == "" {
		t.Errorf("fetched_at empty")
	}
	if out.UsedDefaultResume {
		t.Errorf("used_default_resume should be false")
	}
	if out.PDFError != "" && !strings.Contains(out.PDFError, "typst not installed") {
		t.Errorf("pdf_error: %s", out.PDFError)
	}
}

func TestGetResumeToolAndSchema(t *testing.T) {
	withFakeGitHub(t, "octocat", map[string]map[string]string{"g1": {"resume.json": jsonResumeSample}})
	res, rerr := handle("tools/call", json.RawMessage(`{"name":"get_resume","arguments":{"github_handle":"octocat"}}`))
	if rerr != nil {
		t.Fatalf("get_resume rpc error: %v", rerr)
	}
	txt := res.(map[string]any)["content"].([]map[string]string)[0]["text"]
	var doc map[string]any
	if err := json.Unmarshal([]byte(txt), &doc); err != nil {
		t.Fatalf("get_resume is not JSON: %v", err)
	}
	if _, ok := doc["basics"]; !ok {
		t.Errorf("get_resume document missing basics")
	}
	list, _ := handle("tools/list", nil)
	tools := list.(toolsListResult).Tools
	names := map[string]bool{}
	for _, tool := range tools {
		names[tool["name"].(string)] = true
	}
	if !names["get_resume"] || !names["compile_resume"] {
		t.Errorf("tools = %v", names)
	}
	for _, tool := range tools {
		if tool["name"] == "compile_resume" {
			schema := tool["inputSchema"].(map[string]any)
			if req := schema["required"].([]string); len(req) != 1 || req[0] != "github_handle" {
				t.Errorf("compile_resume required = %v, want [github_handle]", req)
			}
			props := schema["properties"].(map[string]any)
			for _, k := range []string{"github_handle", "job_description", "gist_id", "filename"} {
				if _, ok := props[k]; !ok {
					t.Errorf("compile_resume schema missing %q", k)
				}
			}
		}
	}
}

func TestResumeJSONAsObject(t *testing.T) {
	defer withTempArtifacts(t)()
	args := `{"name":"compile_resume","arguments":{"job_description":"Go engineer","resume_json":{"basics":{"name":"Ada Lovelace","label":"Engineer","summary":"s"},"work":[{"name":"Analytical Engine","position":"Programmer","startDate":"1842","endDate":"1843","highlights":["Wrote the first algorithm"]}],"skills":[{"name":"Math","keywords":["Algorithms"]}]}}}`
	res, rerr := handle("tools/call", json.RawMessage(args))
	if rerr != nil {
		t.Fatalf("rpc error: %v", rerr)
	}
	m := res.(map[string]any)
	if m["isError"] == true {
		t.Fatalf("isError: %v", m["content"])
	}
	out := m["content"].([]map[string]string)[0]["text"]
	if !strings.Contains(out, "Ada Lovelace") || !strings.Contains(out, "Analytical Engine") {
		t.Errorf("object resume_json not mapped: %.200s", out)
	}
}

// Streamable HTTP: GET with Accept: text/event-stream is a request for an SSE
// stream — answer 405 (not 200 JSON). DELETE (session termination) is 405 too.
func TestStreamableHTTPGetIs405(t *testing.T) {
	defer withTempArtifacts(t)()
	srv := httptest.NewServer(newMux())
	defer srv.Close()
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/", nil)
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("GET with Accept: text/event-stream = %d, want 405", resp.StatusCode)
	}
	req2, _ := http.NewRequest(http.MethodDelete, srv.URL+"/", nil)
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("DELETE = %d, want 405", resp2.StatusCode)
	}
	// plain browser/curl GET still gets the info document
	resp3, err := http.Get(srv.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	defer resp3.Body.Close()
	if resp3.StatusCode != 200 {
		t.Errorf("plain GET / = %d, want 200 info JSON", resp3.StatusCode)
	}
}

// With no default resume installed, compile_resume without resume_json returns
// a clear tool error rather than an empty CV.
func TestMissingGitHubHandleIsStructuredError(t *testing.T) {
	defer withTempArtifacts(t)()
	res, rerr := handle("tools/call", json.RawMessage(`{"name":"compile_resume","arguments":{"job_description":"Go engineer"}}`))
	if rerr != nil {
		t.Fatalf("rpc error: %v", rerr)
	}
	m := res.(map[string]any)
	if m["isError"] != true {
		t.Fatalf("want isError tool error when github_handle is missing")
	}
	var out CompileOutput
	if err := json.Unmarshal([]byte(m["content"].([]map[string]string)[0]["text"]), &out); err != nil {
		t.Fatalf("structured error expected: %v", err)
	}
	if out.Status != "error" || out.Error == "" || out.GistLookupStage != "input" {
		t.Errorf("structured error = status:%q stage:%q err:%q", out.Status, out.GistLookupStage, out.Error)
	}
	if out.ResumePDF != "" {
		t.Errorf("no PDF expected on an input error")
	}
}

// altResume is deliberately different from jsonResumeSample: any substitution
// of some other resume is unmistakable.
const altResume = `{"basics":{"name":"Grace Hopper","label":"Rear Admiral","summary":"Compiler pioneer"},
"work":[{"name":"US Navy","position":"Rear Admiral","startDate":"1943-01","endDate":"1986-08","highlights":["Wrote the first compiler"]}],
"skills":[{"name":"Compilers","keywords":["COBOL","FLOW-MATIC"]}]}`

func compileCall(t *testing.T, args map[string]any) (map[string]any, string, bool) {
	t.Helper()
	call := map[string]any{"name": "compile_resume", "arguments": args}
	b, _ := json.Marshal(call)
	res, rerr := handle("tools/call", b)
	if rerr != nil {
		t.Fatalf("rpc error: %v", rerr)
	}
	m := res.(map[string]any)
	text := ""
	if c, ok := m["content"].([]map[string]string); ok && len(c) > 0 {
		text = c[0]["text"]
	}
	return m, text, m["isError"] == true
}

// A supplied resume_json (string) is compiled — never silently replaced by the
// default resume — and the response carries provenance (source_sha256,
// used_default_resume: false).
func TestSuppliedResumeStringIsNotReplacedByDefault(t *testing.T) {
	defer withTempArtifacts(t)()
	m, text, isErr := compileCall(t, map[string]any{"job_description": "COBOL compilers", "resume_json": altResume})
	if isErr {
		t.Fatalf("isError: %s", text)
	}
	var out CompileOutput
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("tool text: %v", err)
	}
	if !strings.Contains(out.Resume, "Grace Hopper") {
		t.Errorf("supplied resume not compiled: %.200s", out.Resume)
	}
	if strings.Contains(out.Resume, "Matt Ji") {
		t.Errorf("default resume substituted for the supplied payload")
	}
	if out.UsedDefaultResume {
		t.Errorf("used_default_resume = true for a supplied resume_json")
	}
	if out.SourceSHA256 != sha256Hex(altResume) {
		t.Errorf("source_sha256 = %s, want sha of the supplied payload", out.SourceSHA256)
	}
	_ = m
}

// Same for resume_json sent as a parsed JSON object.
func TestSuppliedResumeObjectIsNotReplacedByDefault(t *testing.T) {
	defer withTempArtifacts(t)()
	var obj map[string]any
	if err := json.Unmarshal([]byte(altResume), &obj); err != nil {
		t.Fatal(err)
	}
	_, text, isErr := compileCall(t, map[string]any{"job_description": "COBOL compilers", "resume_json": obj})
	if isErr {
		t.Fatalf("isError: %s", text)
	}
	var out CompileOutput
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("tool text: %v", err)
	}
	if !strings.Contains(out.Resume, "Grace Hopper") || strings.Contains(out.Resume, "Matt Ji") {
		t.Errorf("object resume_json not compiled faithfully")
	}
	objBytes, _ := json.Marshal(obj) // the raw JSON of the object argument
	if out.UsedDefaultResume || out.SourceSHA256 != sha256Hex(string(objBytes)) {
		t.Errorf("provenance: used_default=%v sha=%s want=%s", out.UsedDefaultResume, out.SourceSHA256, sha256Hex(string(objBytes)))
	}
}

// Malformed resume_json → explicit structured error (parse_error + source sha),
// never a silent default-resume PDF.
func TestMalformedResumeJSONIsStructuredError(t *testing.T) {
	defer withTempArtifacts(t)()
	_, text, isErr := compileCall(t, map[string]any{"job_description": "x", "resume_json": "not json at all"})
	if !isErr {
		t.Fatalf("malformed resume_json must return isError; got: %.200s", text)
	}
	var out CompileOutput
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("isError payload should be a structured CompileOutput: %v: %s", err, text)
	}
	if out.ParseError == "" {
		t.Errorf("parse_error empty")
	}
	if out.UsedDefaultResume {
		t.Errorf("used_default_resume = true after a parse error")
	}
	if out.SourceSHA256 != sha256Hex("not json at all") {
		t.Errorf("source_sha256 = %q, want sha of the malformed payload", out.SourceSHA256)
	}
	if out.ResumePDF != "" || out.Resume != "" {
		t.Errorf("a parse failure must not return a PDF")
	}
}

// resume_json sent but empty is a caller error — NOT the default resume.
func TestEmptyResumeJSONIsErrorNotDefault(t *testing.T) {
	defer withTempArtifacts(t)()
	_, text, isErr := compileCall(t, map[string]any{"job_description": "x", "resume_json": ""})
	if !isErr {
		t.Fatalf("empty resume_json must be an error, got: %.200s", text)
	}
	if !strings.Contains(text, "resume_json was provided but is empty") {
		t.Errorf("unexpected error text: %.200s", text)
	}
}

// resume_json omitted → documented fallback: used_default_resume: true and the
// source hash is the default resume's.
func TestOmittedResumeJSONResolvesFromGistWithProvenance(t *testing.T) {
	defer withTempArtifacts(t)()
	withFakeGitHub(t, "octocat", map[string]map[string]string{"g1": {"resume.json": jsonResumeSample}})
	_, text, isErr := compileCall(t, map[string]any{"github_handle": "octocat", "job_description": "Kubernetes, Go"})
	if isErr {
		t.Fatalf("isError: %s", text)
	}
	var out CompileOutput
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("tool text: %v", err)
	}
	if out.UsedDefaultResume {
		t.Errorf("used_default_resume = true; there is no default resume any more")
	}
	if out.SourceType != "gist" || out.SourceGistID != "g1" || out.SourceSHA256 != sha256Hex(jsonResumeSample) || out.FetchedAt == "" {
		t.Errorf("provenance = type:%q gist:%q sha:%q fetched:%q", out.SourceType, out.SourceGistID, out.SourceSHA256, out.FetchedAt)
	}
}

// gist_id override: pick that specific gist rather than the newest resume.json.
func TestCompileResumeByGistIDOverride(t *testing.T) {
	defer withTempArtifacts(t)()
	a := `{"basics":{"name":"Old Name","label":"Engineer","summary":"old"},"work":[{"name":"OldCo","position":"Dev","startDate":"2000","endDate":"2001","highlights":["old work"]}]}`
	b := `{"basics":{"name":"New Name","label":"Engineer","summary":"new"},"work":[{"name":"NewCo","position":"Dev","startDate":"2020","endDate":"2021","highlights":["new work"]}]}`
	withFakeGitHub(t, "octocat", map[string]map[string]string{
		"g1": {"resume.json": a},
		"g2": {"resume.json": b},
	})
	_, text, isErr := compileCall(t, map[string]any{"github_handle": "octocat", "gist_id": "g2", "job_description": "engineer"})
	if isErr {
		t.Fatalf("isError: %s", text)
	}
	var out CompileOutput
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("tool text: %v", err)
	}
	if !strings.Contains(out.Resume, "New Name") || strings.Contains(out.Resume, "Old Name") {
		t.Errorf("gist_id override not honoured: %.200s", out.Resume)
	}
	if out.SourceGistID != "g2" {
		t.Errorf("source_gist_id = %q, want g2", out.SourceGistID)
	}
}

// Cache + ETag: a repeated call within the TTL does not hit GitHub; refresh=true
// bypasses the cache; after the TTL a conditional request (If-None-Match → 304)
// revalidates, and a changed gist propagates.
func TestGistCacheAndRefresh(t *testing.T) {
	defer withTempArtifacts(t)()
	old := `{"basics":{"name":"Old Name","summary":"s"},"work":[{"name":"Acme","position":"Dev","startDate":"2000","endDate":"2001","highlights":["old work"]}]}`
	neu := `{"basics":{"name":"New Name","summary":"s"},"work":[{"name":"Acme","position":"Dev","startDate":"2000","endDate":"2001","highlights":["new work"]}]}`
	f, _ := withFakeGitHub(t, "octocat", map[string]map[string]string{"g1": {"resume.json": old}})
	call := map[string]any{"github_handle": "octocat", "job_description": "engineer"}
	_, t1, _ := compileCall(t, call)
	if !strings.Contains(t1, "Old Name") {
		t.Fatalf("first call: %.200s", t1)
	}
	h1 := f.hits
	_, t2, _ := compileCall(t, call)
	if f.hits != h1 {
		t.Errorf("second call hit GitHub again (%d -> %d); cache not used", h1, f.hits)
	}
	if !strings.Contains(t2, "Old Name") {
		t.Errorf("cached content changed unexpectedly")
	}
	// gist edited: within TTL the cache is still served…
	f.set("g1", "resume.json", neu)
	_, t3, _ := compileCall(t, call)
	if !strings.Contains(t3, "Old Name") {
		t.Errorf("within TTL the cached resume should still be served")
	}
	// …refresh=true bypasses the cache and gets the edit.
	rc := map[string]any{"github_handle": "octocat", "job_description": "engineer", "refresh": true}
	_, t4, _ := compileCall(t, rc)
	if !strings.Contains(t4, "New Name") {
		t.Errorf("refresh=true did not pick up the gist edit: %.200s", t4)
	}
	// TTL expiry → conditional request; the fake answers 304 when unchanged.
	gistTTL = time.Millisecond
	time.Sleep(5 * time.Millisecond)
	f.set("g1", "resume.json", old)
	_, t5, _ := compileCall(t, call)
	if !strings.Contains(t5, "Old Name") {
		t.Errorf("after TTL the change should be picked up")
	}
	h2 := f.hits
	time.Sleep(5 * time.Millisecond)
	_, t6, _ := compileCall(t, call)
	if f.hits == h2 {
		t.Errorf("after TTL a conditional revalidation request is expected")
	}
	if f.cond == 0 {
		t.Errorf("expected a 304 conditional response from the fake API")
	}
	if !strings.Contains(t6, "Old Name") {
		t.Errorf("revalidated content wrong")
	}
}

// An unknown GitHub handle is an explicit structured error (stage=gist_not_found),
// not a silently substituted resume.
func TestInvalidGitHubHandleIsExplicitError(t *testing.T) {
	defer withTempArtifacts(t)()
	withFakeGitHub(t, "octocat", map[string]map[string]string{"g1": {"resume.json": jsonResumeSample}})
	_, text, isErr := compileCall(t, map[string]any{"github_handle": "no-such-user-xyz", "job_description": "x"})
	if !isErr {
		t.Fatalf("unknown handle must be an error, got: %.200s", text)
	}
	var out CompileOutput
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("structured error expected: %v", err)
	}
	if out.Status != "error" || out.GistLookupStage != "gist_not_found" || out.GitHubHandle != "no-such-user-xyz" {
		t.Errorf("structured error = %+v", out)
	}
	if out.ResumePDF != "" {
		t.Errorf("no PDF expected on a lookup error")
	}
}

// A handle whose gists exist but none holds resume.json → stage no_resume_gist.
func TestHandleWithoutResumeGistIsExplicitError(t *testing.T) {
	defer withTempArtifacts(t)()
	withFakeGitHub(t, "octocat", map[string]map[string]string{"g1": {"notes.md": "hello"}})
	_, text, isErr := compileCall(t, map[string]any{"github_handle": "octocat", "job_description": "x"})
	if !isErr {
		t.Fatalf("no resume.json gist must be an error: %.200s", text)
	}
	var out CompileOutput
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("structured error expected: %v", err)
	}
	if out.Status != "error" || out.GistLookupStage != "no_resume_gist" {
		t.Errorf("structured error = %+v", out)
	}
}

// A gist resume carrying basics.image / basics.signature compiles with
// warnings (skipped, never fetched) — no failure.
func TestGistResumeWithImageSignatureWarns(t *testing.T) {
	defer withTempArtifacts(t)()
	content := strings.ReplaceAll(jsonResumeSample,
		"https://res.cloudinary.com/de1eajx01/image/upload/v1765739348/lu7yx5irrcpfmisnhfzi.svg",
		"https://res.cloudinary.com/x/y.svg")
	content = strings.ReplaceAll(content,
		"https://res.cloudinary.com/de1eajx01/image/upload/v1765739484/qa7exxxy8xvzzkmjgyxn.png",
		"https://res.cloudinary.com/x/s.png")
	withFakeGitHub(t, "octocat", map[string]map[string]string{"g1": {"resume.json": content}})
	_, text, isErr := compileCall(t, map[string]any{"github_handle": "octocat", "job_description": "engineer"})
	if isErr {
		t.Fatalf("isError: %s", text)
	}
	var out CompileOutput
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("tool text: %v", err)
	}
	joined := strings.Join(out.Warnings, " | ")
	if !strings.Contains(joined, "basics.image skipped") || !strings.Contains(joined, "basics.signature skipped") {
		t.Errorf("warnings = %v, want skipped image+signature warnings", out.Warnings)
	}
	if out.PDFError != "" && !strings.Contains(out.PDFError, "typst not installed") {
		t.Errorf("pdf_error: %s", out.PDFError)
	}
	if !strings.Contains(out.Resume, "Matt Ji") {
		t.Errorf("resume not compiled from the gist")
	}
}

// germanSample is a small JSON Resume v1.0.0 document in German (the shape of
// the user's lebenslauf.json gist: basics with an object location + email).
const germanSample = `{"basics":{"name":"Matt Ji","label":"Systemingenieur","email":"matt@bountystash.com","location":{"city":"Gutach im Breisgau","region":"Baden-Württemberg","countryCode":"DE"},"url":"https://www.bountystash.com","summary":"Ingenieur und Risikoanalyst.","profiles":[{"network":"GitHub","url":"https://github.com/shaoyanji"}]},"work":[{"name":"Bountystash","position":"Gründer","startDate":"2020-06-01","endDate":"2025-08-19","highlights":["Entwickelte Modelle für Energieportfolios."]}],"education":[{"institution":"Albert-Ludwigs-Universität Freiburg","studyType":"Master of Science","area":"Erneuerbare-Energien-Management","startDate":"2011-11-01","endDate":"2014-02-01"}],"skills":[{"name":"Web-Entwicklung","keywords":["HTML","CSS"]}],"languages":[{"language":"Deutsch","fluency":"C1"}]}`

// language "de" resolves lebenslauf.json from the user's gist — not resume.json.
func TestCompileGermanResolvesLebenslaufFromGist(t *testing.T) {
	defer withTempArtifacts(t)()
	withFakeGitHub(t, "octocat", map[string]map[string]string{
		"g-en": {"resume.json": jsonResumeSample},
		"g-de": {"lebenslauf.json": germanSample},
	})
	_, text, isErr := compileCall(t, map[string]any{"github_handle": "octocat", "language": "de", "job_description": "Go Kubernetes"})
	if isErr {
		t.Fatalf("isError: %.300s", text)
	}
	var out CompileOutput
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("tool text: %v", err)
	}
	if out.SourceGistID != "g-de" {
		t.Errorf("source_gist_id = %q, want the lebenslauf gist g-de", out.SourceGistID)
	}
	if !strings.Contains(out.Resume, "Berufserfahrung") || !strings.Contains(out.Resume, "Gründer") {
		t.Errorf("German resume text wrong: %.300s", out.Resume)
	}
	if strings.Contains(out.Resume, "TAILORED RESUME") || strings.Contains(out.Resume, "Experience:") {
		t.Errorf("English headings leaked into the German output")
	}
	if out.PDFError != "" && !strings.Contains(out.PDFError, "typst not installed") {
		t.Errorf("pdf_error: %s", out.PDFError)
	}
}

// A filename of lebenslauf.json implies German even without language.
func TestLebenslaufFilenameImpliesGerman(t *testing.T) {
	if normalizeLang("", "lebenslauf.json") != "de" || normalizeLang("", "resume.json") != "en" {
		t.Errorf("normalizeLang filename inference wrong")
	}
	if resumeFilename("de", "") != "lebenslauf.json" || resumeFilename("en", "") != "resume.json" {
		t.Errorf("resumeFilename wrong: %q %q", resumeFilename("de", ""), resumeFilename("en", ""))
	}
	if resumeFilename("de", "custom.json") != "custom.json" {
		t.Errorf("explicit filename must win")
	}
}

// The German CV record: German label set, the portrait, and a Ziel line.
func TestGermanCVDocHasLabelsAndPhoto(t *testing.T) {
	r, err := parseResume(germanSample)
	if err != nil {
		t.Fatalf("parseResume: %v", err)
	}
	d, err := buildCVJSONLang(r, "Go Kubernetes", "de")
	if err != nil {
		t.Fatalf("buildCVJSONLang: %v", err)
	}
	if d.Lang != "de" {
		t.Errorf("lang = %q", d.Lang)
	}
	if d.Labels["experience"] != "Berufserfahrung" || d.Labels["education"] != "Ausbildung" ||
		d.Labels["skills"] != "Kenntnisse" || d.Labels["languages"] != "Sprachen" || d.Labels["cv"] != "Lebenslauf" {
		t.Errorf("labels = %v", d.Labels)
	}
	if d.Photo != "headshot.png" {
		t.Errorf("photo = %q, want headshot.png", d.Photo)
	}
	if !strings.HasPrefix(d.Profile.Target, "Ziel: ") {
		t.Errorf("target = %q", d.Profile.Target)
	}
	if d.Work[0].Period != "2020-06-01 — 2025-08-19" {
		t.Errorf("period = %q (dates must be verbatim)", d.Work[0].Period)
	}
	// English gets no photo and English labels.
	en, _ := buildCVJSONLang(r, "", "en")
	if en.Photo != "" || en.Labels["experience"] != "Experience" || en.Lang != "en" {
		t.Errorf("English doc wrong: photo=%q labels=%v lang=%q", en.Photo, en.Labels, en.Lang)
	}
}

// The portrait asset is the site's pinned headshot (same bytes, embedded).
func TestHeadshotAssetIsPinned(t *testing.T) {
	if len(headshotPNG) == 0 {
		t.Fatal("headshot not embedded")
	}
	if headshotSHA != "e2a28fd598e37dc05e252297b4efe91bb357af9e2eac29785d1a9c4b5969094c" {
		// sha256 hex of the Cloudinary asset pinned by lib/matt-site.nix
		// (sha256-4qKP1ZjjfcBeJSKXtO/pG7NXr54urCl4XRqcS1lpCUw=).
		t.Errorf("headshot sha = %s", headshotSHA)
	}
}

// Two independent compiles of the same German input are byte-identical.
func TestGermanCVByteIdenticalAcrossCompiles(t *testing.T) {
	if _, err := exec.LookPath("typst"); err != nil {
		t.Skip("typst not installed")
	}
	r, err := parseResume(germanSample)
	if err != nil {
		t.Fatalf("parseResume: %v", err)
	}
	read := func() string {
		defer withTempArtifacts(t)()
		activeKey = "determinism-probe"
		defer func() { activeKey = "" }()
		link, err := renderCV(r, "Go Kubernetes", "de")
		if err != nil {
			t.Fatalf("renderCV: %v", err)
		}
		b, err := os.ReadFile(filepath.Join(artifactsDir, filepath.Base(link)))
		if err != nil {
			t.Fatalf("read artifact: %v", err)
		}
		return sha256Hex(string(b))
	}
	a, b := read(), read()
	if a != b {
		t.Errorf("two compiles differ: %s vs %s", a[:16], b[:16])
	}
}

// The bullet list's item spacing must be at least its wrapped-line leading: at
// 0.15em spacing against 0.5em leading, continuation lines were further apart
// than separate bullets and the gaps sat in the wrong places.
func TestCVListSpacingNotInverted(t *testing.T) {
	if !strings.Contains(cvTemplate, "#set par(leading: 0.30em)") {
		t.Errorf("bullet list paragraph leading is not pinned at 0.30em")
	}
	if !strings.Contains(cvTemplate, "spacing: if compact { 0.25em } else { 0.30em }") {
		t.Errorf("bullet list item spacing is not 0.30em (0.25em compact)")
	}
}
