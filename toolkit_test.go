package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// merge patch (RFC 7386) + insert (prepend) on a JSON Resume document.
func TestApplyTailoringMergePatchAndInsert(t *testing.T) {
	base := `{"basics":{"label":"Systems Engineer","summary":"old profile","email":"a@b.c"},` +
		`"projects":[{"name":"A"}],"skills":[{"name":"S","keywords":["Go"]}]}`
	out, ok, ins, err := applyTailoring(base,
		json.RawMessage(`{"basics":{"label":"Engineering Manager","summary":null}}`),
		json.RawMessage(`{"projects":[{"name":"NEW"}]}`))
	if err != nil {
		t.Fatalf("applyTailoring: %v", err)
	}
	var doc struct {
		Basics struct {
			Label   string `json:"label"`
			Summary string `json:"summary"`
			Email   string `json:"email"`
		} `json:"basics"`
		Projects []struct {
			Name string `json:"name"`
		} `json:"projects"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("tailored document is not JSON: %v", err)
	}
	if doc.Basics.Label != "Engineering Manager" {
		t.Errorf("label = %q, want the override", doc.Basics.Label)
	}
	if doc.Basics.Summary != "" {
		t.Errorf("summary = %q, want null to delete the key", doc.Basics.Summary)
	}
	if doc.Basics.Email != "a@b.c" {
		t.Errorf("email = %q, want the untouched field kept", doc.Basics.Email)
	}
	if len(doc.Projects) != 2 || doc.Projects[0].Name != "NEW" || doc.Projects[1].Name != "A" {
		t.Errorf("projects = %+v, want NEW prepended before A", doc.Projects)
	}
	if strings.Join(ok, ",") != "basics" {
		t.Errorf("overrides applied = %v, want [basics]", ok)
	}
	if strings.Join(ins, ",") != "projects" {
		t.Errorf("inserted = %v, want [projects]", ins)
	}
}

func TestApplyTailoringNoOp(t *testing.T) {
	base := `{"basics":{"name":"Ada"}}`
	out, ok, ins, err := applyTailoring(base, nil, nil)
	if err != nil || out != base || ok != nil || ins != nil {
		t.Errorf("no overrides must return the base untouched: out=%q ok=%v ins=%v err=%v", out, ok, ins, err)
	}
}

// prepareResume resolves the gist and applies overrides/inserts in memory:
// the gist content is not rewritten, the effective payload is what compiles.
func TestPrepareResumeAppliesOverridesAndInserts(t *testing.T) {
	defer withTempArtifacts(t)()
	g, _ := withFakeGitHub(t, "shaoyanji", map[string]map[string]string{
		"g1": {"resume.json": altResume},
	})
	var in CompileInput
	if err := json.Unmarshal([]byte(`{"github_handle":"shaoyanji",
		"resume_overrides":{"basics":{"label":"Engineering Manager"}},
		"resume_insert":{"projects":[{"name":"Fluxgrid","description":"Day-ahead energy desk"}]}}`), &in); err != nil {
		t.Fatal(err)
	}
	prov, eo := prepareResume(&in)
	if eo != nil {
		t.Fatalf("prepareResume error: %+v", eo)
	}
	if prov.SourceType != "gist" || prov.SourceGistID != "g1" {
		t.Errorf("provenance = %+v, want the gist", prov)
	}
	if strings.Join(prov.OverridesApplied, ",") != "basics" || strings.Join(prov.InsertedEntries, ",") != "projects" {
		t.Errorf("applied = %v inserted = %v", prov.OverridesApplied, prov.InsertedEntries)
	}
	r, err := parseResume(in.ResumeJSON)
	if err != nil {
		t.Fatalf("effective resume: %v", err)
	}
	if r.Title != "Engineering Manager" {
		t.Errorf("title = %q, want the overridden label", r.Title)
	}
	if len(r.Projects) == 0 || r.Projects[0].Name != "Fluxgrid" {
		t.Errorf("projects = %+v, want Fluxgrid inserted", r.Projects)
	}
	d, err := buildCVJSONLang(r, "", "en")
	if err != nil {
		t.Fatal(err)
	}
	if d.Profile.Title != "Engineering Manager" {
		t.Errorf("cv title = %q, want the overridden label", d.Profile.Title)
	}
	if g.hits == 0 {
		t.Errorf("the gist was not read")
	}
	// The gist itself still holds the original label.
	if strings.Contains(g.gists["g1"]["resume.json"], "Engineering Manager") {
		t.Errorf("the override rewrote the gist")
	}
}

// score_resume: a deterministic 0-100 ATS screen with keyword coverage,
// findings and the missing keywords.
func TestScoreResumeTool(t *testing.T) {
	defer withTempArtifacts(t)()
	jd := "Senior Platform Engineer\nKubernetes, Terraform, Go, PostgreSQL and observability. You will design CI/CD pipelines."
	call, _ := json.Marshal(map[string]any{
		"name": "score_resume",
		"arguments": map[string]any{
			"resume_json":     jsonResumeSample,
			"job_description": jd,
		},
	})
	res, rerr := handle("tools/call", call)
	if rerr != nil {
		t.Fatalf("rpc error: %v", rerr)
	}
	m := res.(map[string]any)
	if m["isError"] == true {
		t.Fatalf("score_resume errored: %v", m["content"])
	}
	var so ScoreOutput
	if err := json.Unmarshal([]byte(m["content"].([]map[string]string)[0]["text"]), &so); err != nil {
		t.Fatalf("score output: %v", err)
	}
	if so.Status != "ok" || so.Score <= 0 || so.Score > 100 {
		t.Errorf("status=%q score=%d", so.Status, so.Score)
	}
	if len(so.Categories) != 4 {
		t.Fatalf("categories = %d, want 4", len(so.Categories))
	}
	maxes := []int{45, 20, 20, 15}
	sum := 0
	for i, c := range so.Categories {
		if c.Max != maxes[i] || c.Score < 0 || c.Score > c.Max {
			t.Errorf("category %q score=%d max=%d, want max %d", c.Name, c.Score, c.Max, maxes[i])
		}
		sum += c.Score
	}
	if sum != so.Score {
		t.Errorf("category sum %d != score %d", sum, so.Score)
	}
	if so.Band != bandFor(so.Score) || so.Methodology == "" || so.JobTitle == "" {
		t.Errorf("band=%q methodology/empty title=%q", so.Band, so.JobTitle)
	}
	if len(so.JobKeywords) == 0 {
		t.Errorf("no job keywords extracted")
	}
	missing := false
	for _, k := range so.MissingKeywords {
		if k == "observability" {
			missing = true
		}
	}
	if !missing {
		t.Errorf("missing keywords = %v, want observability", so.MissingKeywords)
	}
	// Same input, same score: no LLM, no clock, no randomness.
	call2, _ := json.Marshal(map[string]any{
		"name":      "score_resume",
		"arguments": map[string]any{"resume_json": jsonResumeSample, "job_description": jd},
	})
	res2, _ := handle("tools/call", call2)
	var so2 ScoreOutput
	if err := json.Unmarshal([]byte(res2.(map[string]any)["content"].([]map[string]string)[0]["text"]), &so2); err != nil {
		t.Fatal(err)
	}
	if so2.Score != so.Score {
		t.Errorf("score not deterministic: %d then %d", so.Score, so2.Score)
	}
}

// An override that adds a missing keyword must move the score: the tailoring
// loop (score -> override -> score) works end to end.
func TestScoreResumeOverrideMovesScore(t *testing.T) {
	defer withTempArtifacts(t)()
	jd := "Platform Engineer. Kubernetes, Terraform, observability, Prometheus and OpenTelemetry."
	call := func(args map[string]any) ScoreOutput {
		args["resume_json"] = jsonResumeSample
		args["job_description"] = jd
		b, _ := json.Marshal(map[string]any{"name": "score_resume", "arguments": args})
		res, rerr := handle("tools/call", b)
		if rerr != nil {
			t.Fatalf("rpc: %v", rerr)
		}
		m := res.(map[string]any)
		if m["isError"] == true {
			t.Fatalf("isError: %v", m["content"])
		}
		var so ScoreOutput
		if err := json.Unmarshal([]byte(m["content"].([]map[string]string)[0]["text"]), &so); err != nil {
			t.Fatal(err)
		}
		return so
	}
	before := call(map[string]any{})
	after := call(map[string]any{
		"resume_overrides": map[string]any{
			"skills": []any{map[string]any{"name": "Observability", "keywords": []string{"Prometheus", "OpenTelemetry", "observability"}}},
		},
	})
	if after.Score <= before.Score {
		t.Errorf("score did not move after adding keywords: %d -> %d", before.Score, after.Score)
	}
	if len(after.MissingKeywords) >= len(before.MissingKeywords) {
		t.Errorf("missing keywords did not shrink: %v -> %v", before.MissingKeywords, after.MissingKeywords)
	}
}

func TestScoreResumeRequiresJobDescription(t *testing.T) {
	defer withTempArtifacts(t)()
	b, _ := json.Marshal(map[string]any{
		"name":      "score_resume",
		"arguments": map[string]any{"resume_json": jsonResumeSample},
	})
	res, rerr := handle("tools/call", b)
	if rerr != nil {
		t.Fatalf("rpc: %v", rerr)
	}
	m := res.(map[string]any)
	if m["isError"] != true {
		t.Fatalf("want isError when job_description is missing")
	}
	var so ScoreOutput
	if err := json.Unmarshal([]byte(m["content"].([]map[string]string)[0]["text"]), &so); err != nil {
		t.Fatal(err)
	}
	if so.Status != "error" || so.Error == "" {
		t.Errorf("structured error expected, got %+v", so)
	}
}

// A compile with a posting carries the ATS screen of the compiled resume.
func TestCompileResumeCarriesAtsScore(t *testing.T) {
	defer withTempArtifacts(t)()
	out, err := compileResume(CompileInput{
		JobDescription: "Kubernetes, Terraform, Go, PostgreSQL.",
		ResumeJSON:     jsonResumeSample,
	})
	if err != nil {
		t.Fatalf("compileResume: %v", err)
	}
	if out.AtsScore <= 0 || out.AtsBand == "" {
		t.Errorf("ats_score=%d band=%q, want the screen", out.AtsScore, out.AtsBand)
	}
	// No posting, no score.
	out2, err := compileResume(CompileInput{ResumeJSON: jsonResumeSample})
	if err != nil {
		t.Fatal(err)
	}
	if out2.AtsScore != 0 {
		t.Errorf("ats_score=%d without a posting", out2.AtsScore)
	}
}

// A caller-written cover letter replaces the boilerplate and is what the
// text output carries; the content key changes with it.
func TestCompileResumeCustomCoverLetter(t *testing.T) {
	defer withTempArtifacts(t)()
	cl := "Dear Hiring Manager,\n\nI led the move to Kubernetes here.\n\nSincerely,\nAda Lovelace"
	in := CompileInput{JobDescription: "Go engineer", ResumeJSON: jsonResumeSample, CoverLetter: cl}
	out, err := compileResume(in)
	if err != nil {
		t.Fatalf("compileResume: %v", err)
	}
	if out.CoverLetterSource != "caller" {
		t.Errorf("cover_letter_source = %q, want caller", out.CoverLetterSource)
	}
	if !strings.Contains(out.CoverLetter, "I led the move to Kubernetes here.") {
		t.Errorf("custom letter not used: %.200s", out.CoverLetter)
	}
	if strings.Contains(out.CoverLetter, "I am writing to apply") {
		t.Errorf("boilerplate still present with a custom letter")
	}
	k1 := contentKey(in)
	in2 := in
	in2.CoverLetter = ""
	if contentKey(in2) == k1 {
		t.Errorf("content key ignores the cover letter text")
	}
}

// gcArtifacts: TTL eviction, byte cap eviction (oldest first), and only the
// files this server writes are touched.
func TestGCArtifactsTTLAndCap(t *testing.T) {
	defer withTempArtifacts(t)()
	write := func(name string, age time.Duration, size int) string {
		p := filepath.Join(artifactsDir, name)
		if err := os.WriteFile(p, make([]byte, size), 0644); err != nil {
			t.Fatal(err)
		}
		old := time.Now().Add(-age)
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
		return p
	}
	oldPdf := write("old-resume.pdf", 48*time.Hour, 10)
	oldTyp := write("old-cover.typ", 30*time.Hour, 10)
	newPdf := write("new-resume.pdf", time.Hour, 10)
	foreign := write("keep.txt", 48*time.Hour, 10)

	n, freed := gcArtifacts(24*time.Hour, 1<<20)
	if n != 2 || freed != 20 {
		t.Errorf("removed=%d freed=%d, want 2 and 20", n, freed)
	}
	for _, p := range []string{oldPdf, oldTyp} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("%s survived the TTL sweep", filepath.Base(p))
		}
	}
	for _, p := range []string{newPdf, foreign} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("%s was removed but should stay: %v", filepath.Base(p), err)
		}
	}

	// Cap: three fresh 10-byte files, cap 25 -> exactly one (the oldest) goes.
	a := write("a-resume.pdf", 3*time.Hour, 10)
	b := write("b-resume.pdf", 2*time.Hour, 10)
	c := write("c-resume.pdf", time.Hour, 10)
	if err := os.Remove(newPdf); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(foreign); err != nil {
		t.Fatal(err)
	}
	if n, _ := gcArtifacts(24*time.Hour, 25); n != 1 {
		t.Errorf("cap sweep removed %d files, want 1", n)
	}
	if _, err := os.Stat(a); !os.IsNotExist(err) {
		t.Errorf("oldest file survived the cap sweep")
	}
	for _, p := range []string{b, c} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("%s removed but under the cap: %v", filepath.Base(p), err)
		}
	}
}

// /artifacts/ publishes PDFs only: a .typ source left in the directory (older
// versions wrote the cover letter source there) is not served.
func TestServeArtifactOnlyPDF(t *testing.T) {
	defer withTempArtifacts(t)()
	if err := os.WriteFile(filepath.Join(artifactsDir, "x-cover.typ"), []byte("source"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(artifactsDir, "x-resume.pdf"), []byte("%PDF-1.4"), 0644); err != nil {
		t.Fatal(err)
	}
	mux := newMux()
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/artifacts/x-cover.typ", nil))
	if w.Code != http.StatusNotFound {
		t.Errorf(".typ served with %d, want 404", w.Code)
	}
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/artifacts/x-resume.pdf", nil))
	if w.Code != http.StatusOK {
		t.Errorf("pdf served with %d, want 200", w.Code)
	}
}

// The tool list advertises score_resume and the tailoring arguments.
func TestToolsListHasScoreAndTailoring(t *testing.T) {
	res, rerr := handle("tools/list", nil)
	if rerr != nil {
		t.Fatalf("tools/list: %v", rerr)
	}
	tools := res.(toolsListResult).Tools
	byName := map[string]map[string]any{}
	for _, tool := range tools {
		byName[tool["name"].(string)] = tool
	}
	if _, ok := byName["score_resume"]; !ok {
		t.Fatalf("score_resume missing from tools/list")
	}
	schema := byName["compile_resume"]["inputSchema"].(map[string]any)
	props := schema["properties"].(map[string]any)
	for _, k := range []string{"resume_overrides", "resume_insert", "resume_json", "cover_letter"} {
		if _, ok := props[k]; !ok {
			t.Errorf("compile_resume schema has no %q", k)
		}
	}
	req := schema["required"].([]string)
	if len(req) != 1 || req[0] != "github_handle" {
		t.Errorf("compile_resume required = %v, want only github_handle", req)
	}
	sreq := byName["score_resume"]["inputSchema"].(map[string]any)["required"].([]string)
	if len(sreq) != 2 || sreq[0] != "github_handle" || sreq[1] != "job_description" {
		t.Errorf("score_resume required = %v", sreq)
	}
}
