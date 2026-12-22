package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strings"
)

type Work struct {
	Title   string   `json:"title"`
	Company string   `json:"company"`
	Start   string   `json:"start"`
	End     string   `json:"end"`
	Bullets []string `json:"bullets"`
}

type Education struct {
	Degree      string `json:"degree"`
	Institution string `json:"institution"`
	Year        string `json:"year"`
}

type Resume struct {
	Name      string     `json:"name"`
	Email     string     `json:"email"`
	Phone     string     `json:"phone"`
	Location  string     `json:"location"`
	Summary   string     `json:"summary"`
	Work      []Work     `json:"work"`
	Education []Education `json:"education"`
	Skills    []string   `json:"skills"`
}

type CompileInput struct {
	JobDescription string `json:"job_description"`
	ResumeJSON     string `json:"resume_json"`
}

type CompileOutput struct {
	Resume      string `json:"resume"`
	CoverLetter string `json:"cover_letter"`
}

func parseResume(raw string) (*Resume, error) {
	var r Resume
	if err := json.Unmarshal([]byte(raw), &r); err != nil {
		return nil, err
	}
	return &r, nil
}

// keywords extracts lowercase word tokens (2+ chars, minus stopwords) from the
// posting, deduped, ordered by frequency then alphabetically. The 2-char floor
// keeps short but critical terms like "go", "c++", "aws" from being dropped.
func keywords(jd string) []string {
	counts := map[string]int{}
	stop := map[string]bool{
		"a": true, "an": true, "the": true, "and": true, "or": true, "of": true,
		"to": true, "in": true, "on": true, "for": true, "with": true, "you": true,
		"your": true, "our": true, "its": true, "is": true, "are": true, "be": true,
		"as": true, "at": true, "by": true, "from": true, "we": true, "i": true,
		"it": true, "this": true, "that": true, "will": true, "can": true,
		"have": true, "has": true, "not": true, "all": true, "any": true,
		"via": true, "per": true, "etc": true,
	}
	re := regexp.MustCompile(`\b[a-z0-9][a-z0-9+#._-]*\b`)
	lower := strings.ToLower(jd)
	for _, w := range re.FindAllString(lower, -1) {
		if len(w) < 2 || stop[w] {
			continue
		}
		counts[w]++
	}
	type kv struct {
		k string
		v int
	}
	list := make([]kv, 0, len(counts))
	for k, v := range counts {
		list = append(list, kv{k, v})
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].v == list[j].v {
			return list[i].k < list[j].k
		}
		return list[i].v > list[j].v
	})
	out := make([]string, 0, 25)
	for i, e := range list {
		if i >= 25 {
			break
		}
		out = append(out, e.k)
	}
	return out
}

// matches returns JD keywords that appear in the resume's skills or bullet text.
func matches(r *Resume, kws []string) []string {
	have := map[string]bool{}
	for _, s := range r.Skills {
		have[strings.ToLower(strings.TrimSpace(s))] = true
	}
	for _, w := range r.Work {
		for _, b := range w.Bullets {
			for _, tok := range strings.Fields(strings.ToLower(b)) {
				have[tok] = true
			}
		}
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(kws))
	for _, k := range kws {
		if seen[k] {
			continue
		}
		if have[k] || have[strings.Trim(k, "+#")] {
			out = append(out, k)
			seen[k] = true
		}
	}
	return out
}

func compileResume(in CompileInput) (*CompileOutput, error) {
	r, err := parseResume(in.ResumeJSON)
	if err != nil {
		return nil, fmt.Errorf("bad resume_json: %w", err)
	}
	kws := keywords(in.JobDescription)
	matched := matches(r, kws)

	var sb strings.Builder
	sb.WriteString("TAILORED RESUME\n")
	sb.WriteString(strings.Repeat("=", 40) + "\n")
	fmt.Fprintf(&sb, "Name: %s\n", r.Name)
	if r.Email != "" {
		fmt.Fprintf(&sb, "Email: %s\n", r.Email)
	}
	if r.Phone != "" {
		fmt.Fprintf(&sb, "Phone: %s\n", r.Phone)
	}
	if r.Location != "" {
		fmt.Fprintf(&sb, "Location: %s\n", r.Location)
	}
	fmt.Fprintf(&sb, "\nSummary: %s\n", r.Summary)
	fmt.Fprintf(&sb, "\nSkills: %s\n", strings.Join(r.Skills, ", "))
	fmt.Fprintf(&sb, "\nExperience:\n")
	for _, w := range r.Work {
		fmt.Fprintf(&sb, "  %s — %s (%s to %s)\n", w.Title, w.Company, w.Start, w.End)
		for _, b := range w.Bullets {
			fmt.Fprintf(&sb, "    - %s\n", b)
		}
	}
	fmt.Fprintf(&sb, "\nEducation:\n")
	for _, e := range r.Education {
		fmt.Fprintf(&sb, "  %s, %s (%s)\n", e.Degree, e.Institution, e.Year)
	}
	if len(matched) > 0 {
		fmt.Fprintf(&sb, "\nMatched to posting: %s\n", strings.Join(matched, ", "))
	} else {
		fmt.Fprintf(&sb, "\nMatched to posting: (no direct keyword overlap)\n")
	}

	first := "delivered strong results"
	if len(r.Work) > 0 && len(r.Work[0].Bullets) > 0 {
		first = r.Work[0].Bullets[0]
		if len(first) > 160 {
			first = first[:160] + "..."
		}
	}
	cl := "Dear Hiring Manager,\n\n"
	cl += "I am writing to apply for the role described in your posting. My background in " +
		strings.Join(r.Skills, ", ") + " aligns well with the requirements"
	if len(matched) > 0 {
		cl += ", particularly " + strings.Join(matched, " and ")
	}
	cl += ".\n\nIn my most recent role I " + first + ".\n\n" +
		"I would welcome the chance to discuss how I can contribute to your team.\n\n" +
		"Sincerely,\n" + r.Name

	return &CompileOutput{Resume: sb.String(), CoverLetter: cl}, nil
}

type jsonRPC struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type toolsListResult struct {
	Tools []map[string]any `json:"tools"`
}

func toolResult(text string) map[string]any {
	return map[string]any{
		"content": []map[string]string{{"type": "text", "text": text}},
	}
}

func handle(method string, params json.RawMessage) (any, bool) {
	switch method {
	case "initialize":
		return map[string]any{
			"protocolVersion": "2024-11-05",
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "mcp-bountystash", "version": "0.2.0"},
		}, true
	case "tools/list":
		return toolsListResult{Tools: []map[string]any{
			{
				"name":        "compile_resume",
				"description": "Compile a tailored resume + cover letter from a job description and resume.json.",
				"inputSchema": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"job_description": map[string]any{"type": "string", "description": "The job posting text."},
						"resume_json":     map[string]any{"type": "string", "description": "resume.json as a JSON string."},
					},
					"required": []string{"job_description", "resume_json"},
				},
			},
			{
				"name":        "hello",
				"description": "Return a greeting.",
				"inputSchema": map[string]any{
					"type":       "object",
					"properties": map[string]any{"name": map[string]any{"type": "string"}},
				},
			},
		}}, true
	case "tools/call":
		var p struct {
			Name     string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(params, &p); err != nil {
			return toolResult("bad params"), false
		}
		switch p.Name {
		case "compile_resume":
			var in CompileInput
			if err := json.Unmarshal(p.Arguments, &in); err != nil {
				return toolResult("bad arguments"), false
			}
			out, err := compileResume(in)
			if err != nil {
				return toolResult("error: " + err.Error()), false
			}
			payload, _ := json.Marshal(out)
			return toolResult(string(payload)), true
		case "hello":
			var p2 struct {
				Name string `json:"name"`
			}
			_ = json.Unmarshal(p.Arguments, &p2)
			greeting := "hello"
			if p2.Name != "" {
				greeting = "hello, " + p2.Name
			}
			return toolResult(greeting), true
		}
		return toolResult("unknown tool: " + p.Name), false
	case "ping":
		return map[string]any{}, true
	case "notifications/initialized":
		return nil, false
	}
	return map[string]any{"error": map[string]any{"code": -32601, "message": "method not found"}}, false
}

func jsonResp(w http.ResponseWriter, v any, status int) {
	w.Header().Set("content-type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func main() {
	http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			jsonResp(w, map[string]any{
				"service": "mcp-bountystash",
				"status":  "ok",
				"how":     "POST JSON-RPC 2.0: initialize / tools/list / tools/call",
			}, 200)
			return
		}
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", 405)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var req jsonRPC
		if err := json.Unmarshal(body, &req); err != nil || req.Method == "" {
			jsonResp(w, map[string]any{"jsonrpc": "2.0", "id": nil, "error": map[string]any{"code": -32700, "message": "parse error"}}, 400)
			return
		}
		res, ok := handle(req.Method, req.Params)
		if !ok {
			jsonResp(w, map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": -32601, "message": "method not found"}}, 200)
			return
		}
		if res == nil {
			w.WriteHeader(204)
			return
		}
		jsonResp(w, map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": res}, 200)
	})
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	http.ListenAndServe(":"+port, nil)
}