package main

import (
	"strings"
	"testing"
)

const sampleResume = `{"name":"Matt Ji","email":"m@example.com","phone":"555-0100","location":"Amsterdam","summary":"Backend engineer","work":[{"title":"Software Engineer","company":"Acme","start":"2021","end":"present","bullets":["Built Go microservices on Kubernetes","Designed gRPC APIs and CI/CD"]}],"education":[{"degree":"BS CS","institution":"State","year":"2019"}],"skills":["Go","Kubernetes","gRPC","PostgreSQL","Terraform","Docker"]}`

func TestCompileResumeMatchesAndProducesBoth(t *testing.T) {
	in := CompileInput{
		JobDescription: "Senior Go engineer. Build distributed systems in Go, Kubernetes, gRPC, PostgreSQL, Terraform. Lead a team.",
		ResumeJSON:     sampleResume,
	}
	out, err := compileResume(in)
	if err != nil {
		t.Fatalf("compileResume: %v", err)
	}
	if !strings.Contains(out.Resume, "TAILORED RESUME") {
		t.Errorf("resume missing header")
	}
	if !strings.Contains(out.Resume, "Matt Ji") {
		t.Errorf("resume missing name")
	}
	// Go/Kubernetes/gRPC/PostgreSQL/Terraform should be matched.
	for _, want := range []string{"Go", "Kubernetes", "gRPC", "PostgreSQL", "Terraform"} {
		if !strings.Contains(out.Resume, want) {
			t.Errorf("resume missing matched skill %q", want)
		}
	}
	if !strings.Contains(out.CoverLetter, "Matt Ji") {
		t.Errorf("cover letter missing signature name")
	}
	if !strings.Contains(out.CoverLetter, "Dear Hiring Manager") {
		t.Errorf("cover letter missing salutation")
	}
}

func TestKeywordsOrdering(t *testing.T) {
	kws := keywords("go go go kubernetes grpc")
	if len(kws) == 0 || kws[0] != "go" {
		t.Errorf("expected 'go' first (freq 3), got %v", kws)
	}
}

func TestBadResumeJSON(t *testing.T) {
	if _, err := compileResume(CompileInput{JobDescription: "x", ResumeJSON: "not json"}); err == nil {
		t.Errorf("expected error for bad resume_json")
	}
}

func TestBuildCVJSONMapping(t *testing.T) {
	r := &Resume{
		Name: "Matt Ji", Email: "m@x.com", Location: "Berlin", Summary: "Backend engineer",
		Work:      []Work{{Title: "Engineer", Company: "Acme", Start: "2021", End: "present", Bullets: []string{"Built Go services"}}},
		Education: []Education{{Degree: "BS CS", Institution: "State", Year: "2019"}},
		Skills:    []string{"Go", "Kubernetes"},
	}
	d, err := buildCVJSON(r, "Go Kubernetes SRE platform")
	if err != nil {
		t.Fatalf("buildCVJSON: %v", err)
	}
	if d.Pages != 2 {
		t.Errorf("pages = %d, want 2", d.Pages)
	}
	if d.Profile.Bio != "Backend engineer" {
		t.Errorf("bio = %q, want summary", d.Profile.Bio)
	}
	if len(d.Work) != 1 {
		t.Fatalf("work len = %d, want 1", len(d.Work))
	}
	w := d.Work[0]
	if w.Title != "Acme" || w.Role != "Engineer" {
		t.Errorf("work mapping wrong: title=%q role=%q", w.Title, w.Role)
	}
	if w.Period != "2021 — now" {
		t.Errorf("period = %q, want %q", w.Period, "2021 — now")
	}
	if len(w.Highlights) != 1 || w.Highlights[0] != "Built Go services" {
		t.Errorf("highlights = %v", w.Highlights)
	}
	if len(d.Stack) != 1 || d.Stack[0].Category != "Skills" || len(d.Stack[0].Items) != 2 {
		t.Errorf("stack = %+v, want one Skills group with 2 items", d.Stack)
	}
	if len(d.Education) != 1 || d.Education[0].School != "State" || d.Education[0].Degree != "BS CS" {
		t.Errorf("education = %+v", d.Education)
	}
	if d.Profile.Target == "" {
		t.Errorf("target empty, want a JD-derived target")
	}
	// The ATS read-back must be able to find every record string in the PDF.
	found := map[string]bool{}
	for _, s := range recordStrings(d) {
		found[s] = true
	}
	for _, want := range []string{"Matt Ji", "Acme", "Engineer", "Go", "Kubernetes", "State", "BS CS"} {
		if !found[want] {
			t.Errorf("recordStrings missing %q", want)
		}
	}
}
