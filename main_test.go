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