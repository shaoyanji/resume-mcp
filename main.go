package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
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
	Name      string      `json:"name"`
	Email     string      `json:"email"`
	Phone     string      `json:"phone"`
	Location  string      `json:"location"`
	Summary   string      `json:"summary"`
	Work      []Work      `json:"work"`
	Education []Education `json:"education"`
	Skills    []string    `json:"skills"`
}

type CompileInput struct {
	JobDescription string `json:"job_description"`
	ResumeJSON     string `json:"resume_json"`
}

type CompileOutput struct {
	Resume         string `json:"resume"`
	CoverLetter    string `json:"cover_letter"`
	ResumePDF      string `json:"resume_pdf"`
	CoverLetterPDF string `json:"cover_letter_pdf"`
	PDFError       string `json:"pdf_error,omitempty"`
}

var (
	artifactsDir = envOr("ARTIFACTS_DIR", "/opt/resume-mcp/artifacts")
	publicURL    = strings.TrimSpace(os.Getenv("PUBLIC_URL"))
)

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func newID(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%x", []byte(fmt.Sprintf("%d", os.Getpid())))
	}
	return hex.EncodeToString(b)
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

// esc escapes text for Typst markup so literal #, *, _, [ ] cannot break layout.
func esc(s string) string {
	r := strings.NewReplacer(
		`\`, `\\`,
		`#`, `\#`,
		`*`, `\*`,
		`_`, `\_`,
		`[`, `\[`,
		`]`, `\]`,
	)
	return r.Replace(s)
}

func resumeTypst(r *Resume, matched []string) string {
	var b strings.Builder
	b.WriteString("#set page(size: \"a4\", margin: 1.8cm)\n")
	b.WriteString("#set text(font: \"Libertinus\", size: 10.5pt)\n")
	b.WriteString("#set par(leading: 1.15)\n\n")
	fmt.Fprintf(&b, "#align(center)[text(19pt, weight: bold)[%s]]\n", esc(r.Name))
	var contact []string
	if r.Email != "" {
		contact = append(contact, esc(r.Email))
	}
	if r.Phone != "" {
		contact = append(contact, esc(r.Phone))
	}
	if r.Location != "" {
		contact = append(contact, esc(r.Location))
	}
	if len(contact) > 0 {
		fmt.Fprintf(&b, "#align(center)[%s]\n\n", strings.Join(contact, "  ·  "))
	}
	if r.Summary != "" {
		fmt.Fprintf(&b, "#text(12pt, weight: bold)[Summary]\n%s\n\n", esc(r.Summary))
	}
	fmt.Fprintf(&b, "#text(12pt, weight: bold)[Skills]\n%s\n\n", esc(strings.Join(r.Skills, ", ")))
	fmt.Fprintf(&b, "#text(12pt, weight: bold)[Experience]\n")
	for _, w := range r.Work {
		fmt.Fprintf(&b, "#text(11.5pt, weight: bold)[%s · %s]\n", esc(w.Title), esc(w.Company))
		fmt.Fprintf(&b, "#text(9.5pt)[%s – %s]\n", esc(w.Start), esc(w.End))
		for _, bl := range w.Bullets {
			fmt.Fprintf(&b, "  - %s\n", esc(bl))
		}
		b.WriteString("\n")
	}
	fmt.Fprintf(&b, "#text(12pt, weight: bold)[Education]\n")
	for _, e := range r.Education {
		fmt.Fprintf(&b, "  %s, %s (%s)\n", esc(e.Degree), esc(e.Institution), esc(e.Year))
	}
	if len(matched) > 0 {
		fmt.Fprintf(&b, "\n#text(12pt, weight: bold)[Matched to posting]\n%s\n", esc(strings.Join(matched, ", ")))
	}
	return b.String()
}

func coverLetterTypst(r *Resume, cl string) string {
	var b strings.Builder
	b.WriteString("#set page(size: \"a4\", margin: 2cm)\n")
	b.WriteString("#set text(font: \"Libertinus\", size: 11pt)\n")
	b.WriteString("#set par(leading: 1.3, first-line-indent: 0)\n\n")
	fmt.Fprintf(&b, "#align(center)[text(16pt, weight: bold)[%s]]\n\n", esc(r.Name))
	for _, para := range strings.Split(cl, "\n\n") {
		para = strings.TrimSpace(para)
		if para == "" {
			continue
		}
		para = strings.ReplaceAll(para, "\n", " ")
		fmt.Fprintf(&b, "%s\n\n", esc(para))
	}
	return b.String()
}

// renderPDF compiles a Typst source to PDF in the artifacts dir and returns a link.
func renderPDF(kind, typ string) (string, error) {
	if _, err := exec.LookPath("typst"); err != nil {
		return "", fmt.Errorf("typst not installed on server")
	}
	if err := os.MkdirAll(artifactsDir, 0755); err != nil {
		return "", err
	}
	id := newID(8)
	typPath := filepath.Join(artifactsDir, id+"-"+kind+".typ")
	pdfPath := filepath.Join(artifactsDir, id+"-"+kind+".pdf")
	if err := os.WriteFile(typPath, []byte(typ), 0644); err != nil {
		return "", err
	}
	cmd := exec.Command("typst", "compile", typPath, pdfPath)
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("typst %s: %w: %s", kind, err, out)
	}
	rel := "/artifacts/" + filepath.Base(pdfPath)
	if publicURL != "" {
		return strings.TrimRight(publicURL, "/") + rel, nil
	}
	return rel, nil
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

	out := &CompileOutput{Resume: sb.String(), CoverLetter: cl}
	// Best-effort PDF artifacts: the text result still stands if Typst is missing/fails.
	if rp, err := renderPDF("resume", resumeTypst(r, matched)); err == nil {
		out.ResumePDF = rp
	} else {
		out.PDFError = "resume pdf: " + err.Error() + "; "
	}
	if cp, err := renderPDF("cover", coverLetterTypst(r, cl)); err == nil {
		out.CoverLetterPDF = cp
	} else {
		out.PDFError += "cover pdf: " + err.Error() + "; "
	}
	return out, nil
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
			"serverInfo":      map[string]any{"name": "mcp-bountystash", "version": "0.3.0"},
		}, true
	case "tools/list":
		return toolsListResult{Tools: []map[string]any{
			{
				"name":        "compile_resume",
				"description": "Compile a tailored resume + cover letter from a job description and resume.json. Returns the text AND PDF links (Typst-rendered on the server).",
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

// serveArtifact exposes stored PDFs at /artifacts/<name>.pdf
func serveArtifact(w http.ResponseWriter, r *http.Request) {
	name := filepath.Base(r.URL.Path)
	if name == "." || name == "/" || strings.Contains(r.URL.Path, "..") {
		http.NotFound(w, r)
		return
	}
	f := filepath.Join(artifactsDir, name)
	if !strings.HasPrefix(filepath.Clean(f), filepath.Clean(artifactsDir)+string(os.PathSeparator)) {
		http.NotFound(w, r)
		return
	}
	http.ServeFile(w, r, f)
}

func main() {
	http.HandleFunc("/artifacts/", serveArtifact)
	http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			jsonResp(w, map[string]any{
				"service":     "mcp-bountystash",
				"status":      "ok",
				"how":         "POST JSON-RPC 2.0: initialize / tools/list / tools/call",
				"artifacts":   artifactsDir,
				"public_url":  publicURL,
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