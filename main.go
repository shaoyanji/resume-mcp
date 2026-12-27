package main

import (
	"crypto/rand"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// The real CV template (lib/matt/cv.typ) is embedded so the MCP compiles the
// same document that Matt.bountystash.com/cv.pdf is built from — same design,
// same <typeset> report — and runs the same audited pipeline: typeset
// page-budget check + ATS read-back, instead of shipping a basic left-aligned
// PDF that nobody checked.
//
//go:embed cv.typ
var cvTemplate string

//go:embed headshot.png
var headshotPNG []byte

// headshotSHA pins the portrait: the same Cloudinary asset the site's German
// CV pins by hash (lib/matt-site.nix headshot) — an embedded copy, never fetched.
var headshotSHA = sha256Hex(string(headshotPNG))

//go:embed signature.png
var signaturePNG []byte

// signatureSHA pins the on-file signature PNG (basics.signature Cloudinary
// asset qa7exxxy8xvzzkmjgyxn.png, 164x40, 2391 bytes): the formal cover letter
// embeds this copy, never fetched at compile time.
var signatureSHA = sha256Hex(string(signaturePNG))

// signaturePublicID is the Cloudinary public id of the pinned signature.
const signaturePublicID = "qa7exxxy8xvzzkmjgyxn.png"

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

// Project is an optional rich entry (mirrors cv.typ's projects[]).
type Project struct {
	Name    string `json:"name"`
	URL     string `json:"url,omitempty"`
	Period  string `json:"period,omitempty"`
	Summary string `json:"summary,omitempty"`
}

// StackGroup is an optional skill category (mirrors cv.typ's stack[]).
type StackGroup struct {
	Category string   `json:"category"`
	Items    []string `json:"items"`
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
	// Optional rich fields that let the output reach the cv.pdf spec; derived
	// from the basic fields when absent.
	Title     string       `json:"title,omitempty"`
	Handle    string       `json:"handle,omitempty"`
	Site      string       `json:"site,omitempty"`
	Links     []string     `json:"links,omitempty"`
	Projects  []Project    `json:"projects,omitempty"`
	Stack     []StackGroup `json:"stack,omitempty"`
	Languages string       `json:"languages,omitempty"`
	WorkAuth  string       `json:"workAuth,omitempty"`
	Target    string       `json:"target,omitempty"`
	// Optional asset pointers (JSON Resume basics.image / basics.signature, or
	// the same keys in the flat shape). The compile is offline: these are never
	// fetched. If set they are skipped with a warning instead of failing.
	Image     string `json:"image,omitempty"`
	Signature string `json:"signature,omitempty"`
}

type CompileInput struct {
	// The only required input: the GitHub handle whose resume.json Gist the
	// server resolves (github.com/<handle> gists). No resume payload, no URLs.
	GitHubHandle   string `json:"github_handle"`
	JobDescription string `json:"job_description"`   // optional: tailor when given
	GistID         string `json:"gist_id,omitempty"` // optional: pick a specific gist
	// Language selects the resume document: "en" (default) reads resume.json,
	// "de" reads lebenslauf.json and compiles the German CV with its portrait.
	Language string `json:"language,omitempty"`
	Filename string `json:"filename,omitempty"` // optional: overrides the per-language default
	Refresh  bool   `json:"refresh,omitempty"`  // bypass the gist cache
	// Inline resume: a JSON Resume document that replaces the gist source for
	// this call (a tailored copy, a hand-built variant). Optional; when set the
	// gist is not read.
	ResumeJSON    string `json:"resume_json,omitempty"`
	resumeJSONSet bool   // resume_json present and non-null
	// Tailoring: a merge patch (RFC 7386) applied over the resolved resume —
	// objects merge, null deletes, other values replace. {"basics":{"label":
	// "Engineering Manager"}} moves the CV's title line without touching the
	// gist. Accepts an object or a JSON-encoded string.
	ResumeOverrides json.RawMessage `json:"resume_overrides,omitempty"`
	overridesSet    bool
	// Tailoring: entries prepended to array fields (work, projects, skills,
	// education) or merged into object fields, so a new project or role is the
	// first one a screener reads without rewriting the array. Object or string.
	ResumeInsert json.RawMessage `json:"resume_insert,omitempty"`
	insertSet    bool
	// A finished cover letter body (plain text, paragraphs split on blank
	// lines). Replaces the generated boilerplate; blank uses the generated one.
	CoverLetter string `json:"cover_letter,omitempty"`
	// Optional formal letter metadata (company, recipient, department, role,
	// subject, reference, date). Object or JSON-encoded string.
	CoverLetterMeta json.RawMessage `json:"cover_letter_meta,omitempty"`
}

// UnmarshalJSON accepts resume_json as a JSON string (the documented form) or
// as an inline JSON object: some MCP clients (Gemini's connector among them)
// hand a structured argument where a JSON-encoded string was declared.
func (c *CompileInput) UnmarshalJSON(b []byte) error {
	var raw struct {
		GitHubHandle    string          `json:"github_handle"`
		JobDescription  string          `json:"job_description"`
		GistID          string          `json:"gist_id"`
		Language        string          `json:"language"`
		Filename        string          `json:"filename"`
		Refresh         bool            `json:"refresh"`
		ResumeJSON      json.RawMessage `json:"resume_json"`
		ResumeOverrides json.RawMessage `json:"resume_overrides"`
		ResumeInsert    json.RawMessage `json:"resume_insert"`
		CoverLetter     string          `json:"cover_letter"`
		CoverLetterMeta json.RawMessage `json:"cover_letter_meta"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	c.GitHubHandle = raw.GitHubHandle
	c.JobDescription = raw.JobDescription
	c.GistID = raw.GistID
	c.Language = raw.Language
	c.Filename = raw.Filename
	c.Refresh = raw.Refresh
	c.CoverLetter = raw.CoverLetter
	if v, ok, err := jsonArg(raw.CoverLetterMeta); err != nil {
		return fmt.Errorf("cover_letter_meta: %w", err)
	} else if ok {
		c.CoverLetterMeta = v
	}
	if v, ok, err := jsonArg(raw.ResumeOverrides); err != nil {
		return fmt.Errorf("resume_overrides: %w", err)
	} else if ok {
		c.ResumeOverrides, c.overridesSet = v, true
	}
	if v, ok, err := jsonArg(raw.ResumeInsert); err != nil {
		return fmt.Errorf("resume_insert: %w", err)
	} else if ok {
		c.ResumeInsert, c.insertSet = v, true
	}
	rj := strings.TrimSpace(string(raw.ResumeJSON))
	switch {
	case rj == "" || rj == "null":
		c.ResumeJSON = ""
		c.resumeJSONSet = false
	case rj[0] == '"':
		if err := json.Unmarshal(raw.ResumeJSON, &c.ResumeJSON); err != nil {
			return err
		}
		c.resumeJSONSet = true
	default:
		c.ResumeJSON = rj
		c.resumeJSONSet = true
	}
	return nil
}

type CompileOutput struct {
	Resume         string   `json:"resume"`
	CoverLetter    string   `json:"cover_letter"`
	ResumePDF      string   `json:"resume_pdf"`
	CoverLetterPDF string   `json:"cover_letter_pdf"`
	PDFError       string   `json:"pdf_error,omitempty"`
	Warnings       []string `json:"warnings,omitempty"`
	// Provenance of the document that was actually compiled.
	Status            string `json:"status,omitempty"`      // "ok" | "error"
	UsedDefaultResume bool   `json:"used_default_resume"`   // always false (no default resume exists)
	SourceType        string `json:"source_type,omitempty"` // "gist" | "inline"
	SourceGistID      string `json:"source_gist_id,omitempty"`
	GitHubHandle      string `json:"github_handle,omitempty"`
	SourceSHA256      string `json:"source_sha256,omitempty"` // sha256 of the compiled resume_json
	SourceBytes       int    `json:"source_bytes,omitempty"`
	FetchedAt         string `json:"fetched_at,omitempty"` // RFC3339, when the gist was fetched
	ParseError        string `json:"parse_error,omitempty"`
	// Structured error fields: set when a gist lookup or the resume parse fails
	// (never a silent substitution of some other resume).
	Error           string `json:"error,omitempty"`
	GistLookupStage string `json:"gist_lookup_stage,omitempty"`
	// Tailoring provenance: the top-level keys resume_overrides replaced and
	// resume_insert added, and where the cover letter text came from.
	OverridesApplied  []string `json:"overrides_applied,omitempty"`
	InsertedEntries   []string `json:"inserted_entries,omitempty"`
	CoverLetterSource string   `json:"cover_letter_source,omitempty"` // "generated" | "caller"
	// Formal cover-letter provenance: layout, pinned signature sha and whether
	// the signature image was embedded in the PDF.
	CoverLetterFormat string `json:"cover_letter_format,omitempty"` // "formal"
	SignatureSHA256   string `json:"signature_sha256,omitempty"`
	SignatureRendered bool   `json:"signature_rendered"`
	// ATS screen of the compiled resume against job_description, same formula
	// as score_resume; set only when a posting was given.
	AtsScore int    `json:"ats_score,omitempty"`
	AtsBand  string `json:"ats_band,omitempty"`
}

// version is stamped by the release build (-X main.version=vX.Y.Z).
var version = "dev"

var (
	artifactsDir = envOr("ARTIFACTS_DIR", "/opt/resume-mcp/artifacts")
	publicURL    = strings.TrimSpace(os.Getenv("PUBLIC_URL"))
	// typestBudget is the MAXIMUM page count for a CV (cv.pdf is two pages).
	// The typeset rule is "no spillover, no over-budget": a one-page CV is fine,
	// but a page that carries only a few lines (spillover) or a third page is a
	// defect. Adapted from lib/typeset.nix, which fixes an exact budget for a
	// curated document; the MCP allows any count up to the cap with the floor.
	typestBudget = 2
	minLastMM    = 40 // mm of content the final page must carry (not a spillover)
)

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

// envDuration/envBytes read a numeric knob from the environment and fall back
// to a default when it is missing or unusable — a typo must not disable GC.
func envDuration(k string, def time.Duration) time.Duration {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			return d
		}
	}
	return def
}

func envBytes(k string, def int64) int64 {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && n > 0 {
			return n
		}
	}
	return def
}

// Artifact hygiene. The PDFs live on tmpfs (ARTIFACTS_DIR=/dev/shm/...), so
// they must not accumulate. Defaults are sized from the host: /dev/shm is
// 481 MiB, the service writes ~7 CVs a day (1.1 MB for the two-page German CV,
// ~60 KB for the English one), so the steady state is ~10 MiB and the byte cap
// binds only after a burst. A 15-minute sweep bounds the extra lifetime of a
// dead artifact to the sweep interval — a full readdir of a few hundred files,
// cheaper than tracking every artifact on the hot path. Override with
// ARTIFACT_TTL, ARTIFACT_MAX_BYTES (bytes), GC_INTERVAL.
var (
	artifactTTL      = envDuration("ARTIFACT_TTL", 24*time.Hour)
	artifactMaxBytes = envBytes("ARTIFACT_MAX_BYTES", 64<<20)
	gcInterval       = envDuration("GC_INTERVAL", 15*time.Minute)
)

func newID(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%x", []byte(fmt.Sprintf("%d", os.Getpid())))
	}
	return hex.EncodeToString(b)
}

// jsonResume is the JSON Resume (jsonresume.org) shape: basics.*, work[].name/
// position/highlights, education[].studyType/area/institution, skills[] objects
// with keywords. compile_resume accepts it as well as the flat shape above.
// basics.image / basics.signature are optional pointers (often external URLs);
// they are carried through and skipped with a warning, never fetched.
type jsonResumeWork struct {
	Name       string   `json:"name"`
	Company    string   `json:"company"`
	Position   string   `json:"position"`
	Title      string   `json:"title"`
	StartDate  string   `json:"startDate"`
	Start      string   `json:"start"`
	EndDate    string   `json:"endDate"`
	End        string   `json:"end"`
	Highlights []string `json:"highlights"`
	Bullets    []string `json:"bullets"`
	Summary    string   `json:"summary"`
}

type jsonResumeEducation struct {
	Institution string `json:"institution"`
	School      string `json:"school"`
	StudyType   string `json:"studyType"`
	Degree      string `json:"degree"`
	Area        string `json:"area"`
	Field       string `json:"field"`
	StartDate   string `json:"startDate"`
	Start       string `json:"start"`
	EndDate     string `json:"endDate"`
	End         string `json:"end"`
	Year        string `json:"year"`
}

// skillEntry accepts a JSON Resume skill object ({name, keywords}) and a bare
// string; some callers send skills as ["Go", "Kubernetes"].
type skillEntry struct {
	Name     string
	Keywords []string
}

func (s *skillEntry) UnmarshalJSON(b []byte) error {
	if len(b) > 0 && b[0] == '"' {
		var str string
		if err := json.Unmarshal(b, &str); err != nil {
			return err
		}
		s.Keywords = []string{str}
		return nil
	}
	var o struct {
		Name     string   `json:"name"`
		Keywords []string `json:"keywords"`
		Items    []string `json:"items"`
	}
	if err := json.Unmarshal(b, &o); err != nil {
		return err
	}
	s.Name = o.Name
	s.Keywords = o.Keywords
	if len(s.Keywords) == 0 {
		s.Keywords = o.Items
	}
	return nil
}

// langEntry accepts a JSON Resume language object and a bare string.
type langEntry struct {
	Language string
	Fluency  string
}

func (l *langEntry) UnmarshalJSON(b []byte) error {
	if len(b) > 0 && b[0] == '"' {
		var str string
		if err := json.Unmarshal(b, &str); err != nil {
			return err
		}
		l.Language = str
		return nil
	}
	var o struct {
		Language string `json:"language"`
		Fluency  string `json:"fluency"`
	}
	if err := json.Unmarshal(b, &o); err != nil {
		return err
	}
	l.Language, l.Fluency = o.Language, o.Fluency
	return nil
}

type jsonResumeProject struct {
	Name        string `json:"name"`
	Title       string `json:"title"`
	Description string `json:"description"`
	Summary     string `json:"summary"`
	URL         string `json:"url"`
	StartDate   string `json:"startDate"`
	Start       string `json:"start"`
	EndDate     string `json:"endDate"`
	End         string `json:"end"`
}

// jsonResume is the JSON Resume (jsonresume.org) shape: basics.*, work[].name/
// position/highlights, education[].studyType/area/institution, skills[] objects
// with keywords. compile_resume accepts it as well as the flat shape above.
// basics.image / basics.signature are optional pointers (often external URLs);
// they are carried through and skipped with a warning, never fetched.
//
// Field aliases (company/title/start/end/bullets, experience, string skills,
// etc.) are accepted too: callers mix the flat MCP shape into the JSON Resume
// envelope, and a "work" entry spelled the flat way used to map to nothing —
// an empty Experience section.
type jsonResume struct {
	Basics struct {
		Name      string          `json:"name"`
		Label     string          `json:"label"`
		Title     string          `json:"title"`
		Headline  string          `json:"headline"`
		Email     string          `json:"email"`
		Phone     string          `json:"phone"`
		Summary   string          `json:"summary"`
		Bio       string          `json:"bio"`
		URL       string          `json:"url"`
		Image     string          `json:"image"`
		Signature string          `json:"signature"`
		Location  json.RawMessage `json:"location"`
		Profiles  []struct {
			Network  string `json:"network"`
			Username string `json:"username"`
			URL      string `json:"url"`
		} `json:"profiles"`
	} `json:"basics"`
	Work       []jsonResumeWork      `json:"work"`
	Experience []jsonResumeWork      `json:"experience"`
	Education  []jsonResumeEducation `json:"education"`
	Skills     []skillEntry          `json:"skills"`
	Stack      []skillEntry          `json:"stack"`
	Languages  []langEntry           `json:"languages"`
	Projects   []jsonResumeProject   `json:"projects"`
	// Optional top-level fields of the flat/MCP shape; an override can set
	// them (e.g. a target line for one posting) without rewriting the basics.
	Handle   string `json:"handle"`
	Target   string `json:"target"`
	WorkAuth string `json:"workAuth"`
}

// dateAsGiven returns the caller's date exactly as supplied. A faithful
// compile does not rewrite dates: "2026-09-19" stays "2026-09-19" (the JSON
// Resume schema allows YYYY, YYYY-MM or YYYY-MM-DD).
func dateAsGiven(s string) string { return strings.TrimSpace(s) }

// bareURL drops the scheme so the contact line reads like the flat shape's
// links ("github.com/shaoyanji", not "https://github.com/shaoyanji").
func bareURL(u string) string {
	u = strings.TrimSpace(u)
	u = strings.TrimPrefix(u, "https://")
	u = strings.TrimPrefix(u, "http://")
	return strings.TrimRight(u, "/")
}

// jsonLocation accepts either a string or a JSON Resume location object.
func jsonLocation(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return strings.TrimSpace(s)
	}
	var o struct {
		City        string `json:"city"`
		Region      string `json:"region"`
		CountryCode string `json:"countryCode"`
	}
	if json.Unmarshal(raw, &o) != nil {
		return ""
	}
	parts := make([]string, 0, 3)
	for _, p := range []string{o.City, o.Region, o.CountryCode} {
		if p = strings.TrimSpace(p); p != "" {
			parts = append(parts, p)
		}
	}
	return strings.Join(parts, ", ")
}

// pick returns the first non-empty (trimmed) value.
func pick(vs ...string) string {
	for _, v := range vs {
		if v = strings.TrimSpace(v); v != "" {
			return v
		}
	}
	return ""
}

// toResume flattens the JSON Resume shape onto the MCP's Resume contract.
// Field aliases are resolved with pick() so a payload that mixes the flat
// MCP names (title/company/start/bullets) into the JSON Resume envelope maps
// to a real Experience/Skills section instead of rendering blank.
func (jr *jsonResume) toResume() *Resume {
	r := &Resume{
		Name:      strings.TrimSpace(jr.Basics.Name),
		Email:     strings.TrimSpace(jr.Basics.Email),
		Phone:     strings.TrimSpace(jr.Basics.Phone),
		Location:  jsonLocation(jr.Basics.Location),
		Summary:   pick(jr.Basics.Summary, jr.Basics.Bio),
		Title:     pick(jr.Basics.Label, jr.Basics.Title, jr.Basics.Headline),
		Image:     strings.TrimSpace(jr.Basics.Image),
		Signature: strings.TrimSpace(jr.Basics.Signature),
		Handle:    strings.TrimSpace(jr.Handle),
		Target:    strings.TrimSpace(jr.Target),
		WorkAuth:  strings.TrimSpace(jr.WorkAuth),
	}
	if u := bareURL(jr.Basics.URL); u != "" {
		r.Site = u
	}
	for _, p := range jr.Basics.Profiles {
		if u := bareURL(p.URL); u != "" {
			r.Links = append(r.Links, u)
		}
	}
	work := jr.Work
	if len(work) == 0 {
		work = jr.Experience
	}
	for _, w := range work {
		end := dateAsGiven(pick(w.EndDate, w.End))
		if end == "" {
			end = "present"
		}
		bullets := w.Highlights
		if len(bullets) == 0 {
			bullets = w.Bullets
		}
		if len(bullets) == 0 && strings.TrimSpace(w.Summary) != "" {
			bullets = []string{strings.TrimSpace(w.Summary)}
		}
		r.Work = append(r.Work, Work{
			Title:   pick(w.Position, w.Title),
			Company: pick(w.Name, w.Company),
			Start:   dateAsGiven(pick(w.StartDate, w.Start)),
			End:     end,
			Bullets: bullets,
		})
	}
	for _, e := range jr.Education {
		deg := pick(e.StudyType, e.Degree)
		if a := pick(e.Area, e.Field); a != "" {
			if deg != "" {
				deg += ", " + a
			} else {
				deg = a
			}
		}
		year := dateAsGiven(pick(e.StartDate, e.Start, e.Year))
		if y := dateAsGiven(pick(e.EndDate, e.End)); y != "" && year != "" && y != year {
			year += " — " + y
		} else if y != "" && year == "" {
			year = y
		}
		r.Education = append(r.Education, Education{
			Degree:      deg,
			Institution: pick(e.Institution, e.School),
			Year:        year,
		})
	}
	skills := append(append([]skillEntry{}, jr.Skills...), jr.Stack...)
	var unnamed []string
	for _, s := range skills {
		items := append([]string{}, s.Keywords...)
		if len(items) == 0 && strings.TrimSpace(s.Name) != "" {
			items = []string{strings.TrimSpace(s.Name)}
		}
		if len(items) == 0 {
			continue
		}
		if strings.TrimSpace(s.Name) == "" {
			// bare-string skills share one "Skills" group instead of one group each
			unnamed = append(unnamed, items...)
			continue
		}
		r.Stack = append(r.Stack, StackGroup{Category: strings.TrimSpace(s.Name), Items: items})
		r.Skills = append(r.Skills, items...)
	}
	if len(unnamed) > 0 {
		r.Stack = append(r.Stack, StackGroup{Category: "Skills", Items: unnamed})
		r.Skills = append(r.Skills, unnamed...)
	}
	langs := make([]string, 0, len(jr.Languages))
	for _, l := range jr.Languages {
		s := strings.TrimSpace(l.Language)
		if f := strings.TrimSpace(l.Fluency); f != "" {
			s += " (" + f + ")"
		}
		if s != "" {
			langs = append(langs, s)
		}
	}
	r.Languages = strings.Join(langs, ", ")
	for _, p := range jr.Projects {
		period := dateAsGiven(pick(p.StartDate, p.Start))
		if e := dateAsGiven(pick(p.EndDate, p.End)); e != "" {
			if period != "" {
				period += " — " + e
			} else {
				period = e
			}
		}
		r.Projects = append(r.Projects, Project{
			Name:    pick(p.Name, p.Title),
			URL:     bareURL(p.URL),
			Period:  period,
			Summary: pick(p.Description, p.Summary),
		})
	}
	return r
}

// shapeSummary describes a resume_json payload's structure without its values
// (top-level keys, first-item keys of the array fields, scalar vs object) so a
// mis-mapped payload can be diagnosed from the server log with no PII.
func shapeSummary(raw string) string {
	var m map[string]json.RawMessage
	if json.Unmarshal([]byte(raw), &m) != nil {
		return "invalid-json"
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteString("keys=" + strings.Join(keys, ","))
	for _, k := range []string{"work", "experience", "skills", "stack", "projects", "education", "languages"} {
		v, ok := m[k]
		if !ok {
			continue
		}
		var arr []json.RawMessage
		if json.Unmarshal(v, &arr) != nil {
			b.WriteString(" " + k + "=non-array")
			continue
		}
		if len(arr) == 0 {
			b.WriteString(" " + k + "=[]")
			continue
		}
		var obj map[string]json.RawMessage
		if json.Unmarshal(arr[0], &obj) == nil {
			kk := make([]string, 0, len(obj))
			for x := range obj {
				kk = append(kk, x)
			}
			sort.Strings(kk)
			fmt.Fprintf(&b, " %s[%d]={%s}", k, len(arr), strings.Join(kk, ","))
		} else {
			fmt.Fprintf(&b, " %s[%d]=scalar", k, len(arr))
		}
	}
	return b.String()
}

// parseResume accepts both shapes: the flat contract (name/email/work[].title…)
// and JSON Resume (basics.*, skills[] objects). A payload with "basics" is the
// JSON Resume shape — the flat struct cannot take it (skills objects into
// []string), which used to surface as the misleading "method not found".
func parseResume(raw string) (*Resume, error) {
	var probe map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &probe); err != nil {
		return nil, err
	}
	if _, ok := probe["basics"]; ok {
		var jr jsonResume
		if err := json.Unmarshal([]byte(raw), &jr); err != nil {
			return nil, err
		}
		return jr.toResume(), nil
	}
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
	re := regexp.MustCompile(`\b[a-z0-9][a-z0-9+#._/-]*\b`)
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

// ---- cv.json record (mirrors lib/matt/cv.typ's expected schema) ----

type cvWork struct {
	Title       string   `json:"title"`
	Role        string   `json:"role"`
	Period      string   `json:"period"`
	Description string   `json:"description"`
	Highlights  []string `json:"highlights"`
}

type cvProject struct {
	Name    string `json:"name"`
	URL     string `json:"url"`
	Period  string `json:"period"`
	Summary string `json:"summary"`
}

type cvEducation struct {
	School string `json:"school"`
	Degree string `json:"degree"`
	Period string `json:"period"`
}

type cvStack struct {
	Category string   `json:"category"`
	Items    []string `json:"items"`
}

type cvDoc struct {
	Lang        string            `json:"lang"`
	Pages       int               `json:"pages"`
	InlineDates bool              `json:"inlineDates"`
	Site        string            `json:"site"`
	Links       []string          `json:"links"`
	Labels      map[string]string `json:"labels,omitempty"`
	Photo       string            `json:"photo,omitempty"`
	Profile     struct {
		Name      string `json:"name"`
		Title     string `json:"title"`
		Handle    string `json:"handle"`
		Location  string `json:"location"`
		Bio       string `json:"bio"`
		Target    string `json:"target"`
		Languages string `json:"languages"`
		WorkAuth  string `json:"workAuth"`
	} `json:"profile"`
	Work      []cvWork      `json:"work"`
	Projects  []cvProject   `json:"projects"`
	Education []cvEducation `json:"education"`
	Stack     []cvStack     `json:"stack"`
}

// jobTarget derives a "Target:" line from the posting so the PDF reflects the
// role; falls back to the resume's own target when the posting yields nothing.
func jobTarget(jd string, r *Resume, lang string) string {
	if r.Target != "" {
		return r.Target
	}
	kws := keywords(jd)
	if len(kws) == 0 {
		return ""
	}
	// Drop generic action verbs so the target reads as skills/roles, not
	// "operate, actions, build, cd, ci, code".
	verb := map[string]bool{
		"operate": true, "build": true, "lead": true, "design": true,
		"manage": true, "develop": true, "work": true, "use": true, "used": true,
		"implement": true, "maintain": true, "support": true, "drive": true,
		"action": true, "actions": true, "strong": true, "required": true,
		"experience": true, "team": true, "teams": true, "including": true,
	}
	filtered := make([]string, 0, len(kws))
	for _, k := range kws {
		if verb[k] {
			continue
		}
		filtered = append(filtered, k)
	}
	if len(filtered) == 0 {
		filtered = kws
	}
	n := len(filtered)
	if n > 6 {
		n = 6
	}
	prefix := "Target: "
	if lang == "de" {
		prefix = "Ziel: "
	}
	return prefix + strings.Join(filtered[:n], ", ")
}

// cvLabelsFor is the CV's closed heading set per language — the same map as
// lib/matt-site.nix cvLabels, which cv.typ reads (an English heading in a
// German CV would fail the ATS heading match).
func cvLabelsFor(lang string) map[string]string {
	if lang == "de" {
		return map[string]string{
			"cv": "Lebenslauf", "experience": "Berufserfahrung", "projects": "Projekte",
			"education": "Ausbildung", "skills": "Kenntnisse", "languages": "Sprachen",
			"page": "Seite", "of": "von",
		}
	}
	return map[string]string{
		"cv": "CV", "experience": "Experience", "projects": "Projects",
		"education": "Education", "skills": "Skills", "languages": "Languages",
		"page": "page", "of": "of",
	}
}

// normalizeLang maps the language argument to "de" or "en". A filename of
// lebenslauf.json implies German even when language is omitted.
func normalizeLang(language, filename string) string {
	switch strings.ToLower(strings.TrimSpace(language)) {
	case "de", "de-de", "german", "deutsch":
		return "de"
	case "en", "en-us", "en-gb", "english":
		return "en"
	}
	if strings.EqualFold(filepath.Base(strings.TrimSpace(filename)), "lebenslauf.json") {
		return "de"
	}
	return "en"
}

// resumeFilename is the gist file for a language: lebenslauf.json for German,
// resume.json otherwise (an explicit filename wins).
func resumeFilename(language, filename string) string {
	if f := strings.TrimSpace(filename); f != "" {
		return f
	}
	if language == "de" {
		return "lebenslauf.json"
	}
	return "resume.json"
}

// buildCVJSON maps the resume (+ posting) into the cv.typ record. The basic
// fields derive the rich ones (summary->bio, skills->stack, work/education
// shaped to cv.typ's entries); optional rich fields override.
func buildCVJSON(r *Resume, jd string) (cvDoc, error) { return buildCVJSONLang(r, jd, "en") }

func buildCVJSONLang(r *Resume, jd, lang string) (cvDoc, error) {
	var d cvDoc
	d.Lang = lang
	d.Labels = cvLabelsFor(lang)
	if lang == "de" {
		d.Photo = "headshot.png"
	}
	d.Pages = typestBudget
	d.InlineDates = false
	d.Site = r.Site
	d.Links = r.Links
	// Emit empty arrays, not null: cv.typ calls .at(0) on links and iterates
	// the others, and JSON null is not an array ("type none has no method at").
	if d.Links == nil {
		d.Links = []string{}
	}
	// Dedupe links and drop the site (shown separately) so the contact line
	// never repeats the site or orphan a bullet on its own line.
	{
		seen := map[string]bool{}
		ded := make([]string, 0, len(d.Links))
		for _, l := range d.Links {
			l = strings.TrimSpace(l)
			if l == "" || l == d.Site || seen[l] {
				continue
			}
			seen[l] = true
			ded = append(ded, l)
		}
		d.Links = ded
	}
	d.Work = []cvWork{}
	d.Projects = []cvProject{}
	d.Education = []cvEducation{}
	d.Stack = []cvStack{}

	d.Profile.Name = r.Name
	if r.Title != "" {
		d.Profile.Title = r.Title
	} else {
		d.Profile.Title = "Curriculum Vitae"
	}
	d.Profile.Handle = r.Handle
	if d.Profile.Handle == "" {
		d.Profile.Handle = r.Email
	}
	d.Profile.Location = r.Location
	d.Profile.Bio = r.Summary
	d.Profile.Target = jobTarget(jd, r, lang)
	d.Profile.Languages = r.Languages
	d.Profile.WorkAuth = r.WorkAuth

	for _, w := range r.Work {
		cw := cvWork{Title: w.Company, Role: w.Title, Highlights: w.Bullets}
		switch {
		case w.Start != "" && w.End != "" && w.End != "present":
			cw.Period = w.Start + " — " + w.End
		case w.Start != "" && w.End == "present":
			cw.Period = w.Start + " — " + map[string]string{"de": "heute", "en": "now"}[lang]
		case w.Start != "":
			cw.Period = w.Start
		default:
			cw.Period = ""
		}
		d.Work = append(d.Work, cw)
	}

	for _, p := range r.Projects {
		d.Projects = append(d.Projects, cvProject{Name: p.Name, URL: p.URL, Period: p.Period, Summary: p.Summary})
	}

	for _, e := range r.Education {
		d.Education = append(d.Education, cvEducation{School: e.Institution, Degree: e.Degree, Period: e.Year})
	}

	if len(r.Stack) > 0 {
		for _, g := range r.Stack {
			d.Stack = append(d.Stack, cvStack{Category: g.Category, Items: g.Items})
		}
	} else if len(r.Skills) > 0 {
		d.Stack = append(d.Stack, cvStack{Category: "Skills", Items: r.Skills})
	}

	return d, nil
}

// recordStrings collects the literal strings the ATS read-back must find in the
// PDF, so a template drop or a reworded heading fails the audit instead of
// shipping a document that no longer says what the record says.
func recordStrings(d cvDoc) []string {
	var s []string
	add := func(v string) {
		v = strings.TrimSpace(v)
		if v != "" {
			s = append(s, v)
		}
	}
	add(d.Profile.Name)
	add(d.Profile.Title)
	for _, w := range d.Work {
		add(w.Title)
		add(w.Role)
		for _, h := range w.Highlights {
			add(h)
		}
	}
	// cv.typ renders only d.projects.slice(0, min(6, len)) — auditing project
	// names the template never draws fails every CV with more than six.
	for i, p := range d.Projects {
		if i >= 6 {
			break
		}
		add(p.Name)
	}
	for _, e := range d.Education {
		add(e.School)
		add(e.Degree)
	}
	for _, g := range d.Stack {
		for _, it := range g.Items {
			add(it)
		}
	}
	return s
}

// typesetCheck runs the same rule as lib/typeset.nix: the <typeset> report must
// exist, pages must equal the budget, and a final page must carry real content
// (a spillover is not a page). Needs typst on PATH.
func typesetCheck(workDir, source string, budget, minLast int) error {
	cmd := exec.Command("typst", "eval", "--root", workDir, "--in", source, "--format", "json", `query(<typeset>).first().value`)
	out, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("typeset: no <typeset> report (template must end with one): %v", err)
	}
	var rep struct {
		Pages int     `json:"pages"`
		Last  float64 `json:"last"`
	}
	if err := json.Unmarshal(out, &rep); err != nil {
		return fmt.Errorf("typeset: bad report: %v", err)
	}
	if rep.Pages > budget {
		return fmt.Errorf("typeset: made %d page(s), over the %d-page budget", rep.Pages, budget)
	}
	if rep.Pages > 1 && rep.Last < float64(minLast) {
		return fmt.Errorf("typeset: ends with %.0f mm on the last page (floor %d mm) — spillover, not a page", rep.Last, minLast)
	}
	return nil
}

// atsCheck reads the PDF back in reading order (pdftotext, not -layout) and
// verifies the record's strings appear and no word is hyphenated at a line end —
// the cv-ats-check.sh rules, in-process so the MCP refuses to ship a PDF that
// drifted from its record.
func atsCheck(pdfPath string, d cvDoc) error {
	cmd := exec.Command("pdftotext", pdfPath, "-")
	out, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("ats: pdftotext failed: %v", err)
	}
	text := string(out)
	norm := strings.Join(strings.Fields(text), " ")
	// A URL breaks after "/" in the PDF, so the read-back has a space inside it
	// (github.com/ shaoyanji): accept a string that matches with all whitespace
	// removed before failing it.
	flatNoSpace := strings.ReplaceAll(norm, " ", "")
	for _, s := range recordStrings(d) {
		ns := strings.Join(strings.Fields(s), " ")
		if strings.Contains(norm, ns) {
			continue
		}
		if strings.Contains(flatNoSpace, strings.ReplaceAll(ns, " ", "")) {
			continue
		}
		return fmt.Errorf("ats: record string not found in PDF: %q", s)
	}
	// No word hyphenated at a line end (a line ending in "-" whose next line
	// continues a lowercase word).
	lines := strings.Split(text, "\n")
	for i := 0; i+1 < len(lines); i++ {
		if strings.HasSuffix(strings.TrimRight(lines[i], " "), "-") {
			next := strings.TrimLeft(lines[i+1], " ")
			if next != "" && next[0] >= 'a' && next[0] <= 'z' {
				return fmt.Errorf("ats: word hyphenated at line end near %q", strings.TrimSpace(lines[i]))
			}
		}
	}
	return nil
}

// activeKey, when set, makes renderCV/renderPDF write content-addressed
// artifacts (<key>-resume.pdf / <key>-cover.pdf) instead of random IDs, so
// identical inputs reuse the same PDF instead of re-generating/re-writing.
var activeKey string

// sha256Hex is the full lowercase sha256 of s.
func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// templateHash pins the embedded cv.typ: an artifact is the product of the
// compiler, the template and the inputs.
var templateHash = func() string {
	sum := sha256.Sum256([]byte(cvTemplate))
	return hex.EncodeToString(sum[:])[:16]
}()

func contentKey(in CompileInput) string {
	h := sha256.New()
	// The artifact key is a function of (compiler version, template,
	// job_description hash, resume content hash): distinct resume content can
	// never collide with another resume's artifacts, and a new release (or
	// template edit) never serves a stale PDF rendered by an older one.
	h.Write([]byte(version))
	h.Write([]byte{0})
	h.Write([]byte(templateHash))
	h.Write([]byte{0})
	h.Write([]byte(normalizeLang(in.Language, in.Filename)))
	h.Write([]byte{0})
	h.Write([]byte(headshotSHA[:16]))
	h.Write([]byte{0})
	h.Write([]byte(sha256Hex(in.JobDescription)))
	h.Write([]byte{0})
	h.Write([]byte(sha256Hex(in.ResumeJSON)))
	h.Write([]byte{0})
	h.Write([]byte(sha256Hex(in.CoverLetter)))
	h.Write([]byte{0})
	h.Write([]byte(sha256Hex(string(in.CoverLetterMeta))))
	h.Write([]byte{0})
	h.Write([]byte(signatureSHA[:16]))
	return hex.EncodeToString(h.Sum(nil))[:32]
}

func pdfLink(name string) string {
	rel := "/artifacts/" + name
	if publicURL != "" {
		return strings.TrimRight(publicURL, "/") + rel
	}
	return rel
}

// gcArtifacts trims tmpfs artifacts: deletes files older than maxAge, and when
// total exceeds maxBytes deletes oldest-first until under cap. Server-side
// hygiene so no artifact trash accumulates on a host with no persistent storage.
// Returns the files removed and the bytes freed.
func gcArtifacts(maxAge time.Duration, maxBytes int64) (int, int64) {
	entries, err := os.ReadDir(artifactsDir)
	if err != nil {
		return 0, 0
	}
	now := time.Now()
	var removed int
	var freed int64
	type item struct {
		name string
		age  time.Duration
		size int64
	}
	var items []item
	var total int64
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		n := e.Name()
		// Only what this server writes: the PDFs it serves and the .typ
		// sources older versions left beside them.
		if !strings.HasSuffix(n, ".pdf") && !strings.HasSuffix(n, ".typ") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		age := now.Sub(info.ModTime())
		if age > maxAge {
			if err := os.Remove(filepath.Join(artifactsDir, n)); err == nil {
				removed++
				freed += info.Size()
			}
			continue
		}
		items = append(items, item{n, age, info.Size()})
		total += info.Size()
	}
	if maxBytes > 0 && total > maxBytes {
		sort.Slice(items, func(i, j int) bool { return items[i].age > items[j].age }) // oldest first
		for _, it := range items {
			if total <= maxBytes {
				break
			}
			if err := os.Remove(filepath.Join(artifactsDir, it.name)); err == nil {
				removed++
				freed += it.size
				total -= it.size
			}
		}
	}
	if removed > 0 {
		log.Printf("gc artifacts: removed=%d freed_bytes=%d remaining_bytes=%d ttl=%s cap_bytes=%d",
			removed, freed, total, maxAge, maxBytes)
	}
	return removed, freed
}

// renderCV compiles the embedded cv.typ against a generated cv.json record and
// runs the audited pipeline (typeset budget + ATS read-back) before returning a
// link. On any audit failure it returns the defect and no link, so a defective
// PDF is never served as if it were fine.
func renderCV(r *Resume, jd, lang string) (string, error) {
	if _, err := exec.LookPath("typst"); err != nil {
		return "", fmt.Errorf("typst not installed on server")
	}
	d, err := buildCVJSONLang(r, jd, lang)
	if err != nil {
		return "", err
	}
	record, err := json.MarshalIndent(d, "", "  ")
	if err != nil {
		return "", err
	}
	work, err := os.MkdirTemp("", "resume-cv-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(work)
	// The template reads "cv.json" relative to its root.
	if err := os.WriteFile(filepath.Join(work, "cv.json"), record, 0644); err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(work, "cv.typ"), []byte(cvTemplate), 0644); err != nil {
		return "", err
	}
	if d.Photo != "" {
		// The portrait is the embedded copy of the asset the site's German CV
		// pins; the compile stays offline.
		if err := os.WriteFile(filepath.Join(work, d.Photo), headshotPNG, 0644); err != nil {
			return "", err
		}
	}
	pdf := filepath.Join(work, "cv.pdf")
	compile := exec.Command("typst", "compile", "--pdf-standard", "ua-1", "--root", work, filepath.Join(work, "cv.typ"), pdf)
	// Byte-identical output: typst stamps the PDF with SOURCE_DATE_EPOCH (its
	// --creation-timestamp default) and a Nix build pins it; a fixed epoch here
	// makes the same input compile to the same bytes twice.
	compile.Env = append(os.Environ(), "SOURCE_DATE_EPOCH=1")
	if out, err := compile.CombinedOutput(); err != nil {
		return "", fmt.Errorf("typst compile: %w: %s", err, out)
	}
	// Audit 1: typeset page budget + last-page content floor.
	if err := typesetCheck(work, filepath.Join(work, "cv.typ"), typestBudget, minLastMM); err != nil {
		return "", err
	}
	// Audit 2: ATS read-back — the PDF must say what the record says.
	if err := atsCheck(pdf, d); err != nil {
		return "", err
	}
	// Publish and expose.
	if err := os.MkdirAll(artifactsDir, 0755); err != nil {
		return "", err
	}
	stem := newID(8)
	if activeKey != "" {
		stem = activeKey
	}
	name := stem + "-resume.pdf"
	dst := filepath.Join(artifactsDir, name)
	in, err := os.Open(pdf)
	if err != nil {
		return "", err
	}
	out, err := os.Create(dst)
	if err != nil {
		in.Close()
		return "", err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		in.Close()
		return "", err
	}
	out.Close()
	in.Close()
	rel := "/artifacts/" + name
	if publicURL != "" {
		return strings.TrimRight(publicURL, "/") + rel, nil
	}
	return rel, nil
}

// renderPDF compiles a Typst source to PDF (simple, for the cover letter) and
// returns a link. Kept separate from renderCV so the CV gets the full audit.
func renderPDF(kind, typ string) (string, error) {
	if _, err := exec.LookPath("typst"); err != nil {
		return "", fmt.Errorf("typst not installed on server")
	}
	if err := os.MkdirAll(artifactsDir, 0755); err != nil {
		return "", err
	}
	id := newID(8)
	if activeKey != "" {
		id = activeKey
	}
	// Compile in a scratch dir: the .typ source is build litter and would be
	// served from /artifacts/ like any other file; only the PDF is published.
	work, err := os.MkdirTemp("", "resume-pdf-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(work)
	typPath := filepath.Join(work, id+"-"+kind+".typ")
	pdfPath := filepath.Join(work, id+"-"+kind+".pdf")
	if err := os.WriteFile(typPath, []byte(typ), 0644); err != nil {
		return "", err
	}
	// The embedded signature asset is copied into the scratch dir so Typst
	// resolves image("signature.png") offline (never fetched).
	if err := os.WriteFile(filepath.Join(work, "signature.png"), signaturePNG, 0644); err != nil {
		return "", err
	}
	cmd := exec.Command("typst", "compile", typPath, pdfPath)
	cmd.Env = append(os.Environ(), "SOURCE_DATE_EPOCH=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("typst %s: %w: %s", kind, err, out)
	}
	pdf, err := os.ReadFile(pdfPath)
	if err != nil {
		return "", err
	}
	dst := filepath.Join(artifactsDir, id+"-"+kind+".pdf")
	if err := os.WriteFile(dst, pdf, 0644); err != nil {
		return "", err
	}
	rel := "/artifacts/" + filepath.Base(dst)
	if publicURL != "" {
		return strings.TrimRight(publicURL, "/") + rel, nil
	}
	return rel, nil
}

func esc(s string) string {
	r := strings.NewReplacer(
		`\`, `\\`,
		`#`, `\#`,
		`*`, `\*`,
		`_`, `\_`,
		`[`, `\[`,
		`]`, `\]`,
		`<`, `\<`,
		`>`, `\>`,
		`@`, `\@`,
		`$`, `\$`,
		`~`, `\~`,
	)
	return r.Replace(s)
}

// CoverLetterMeta is the optional formal-letter metadata (all fields optional).
type CoverLetterMeta struct {
	Company    string `json:"company"`
	Recipient  string `json:"recipient"`
	Department string `json:"department"`
	Role       string `json:"role"`
	Subject    string `json:"subject"`
	Reference  string `json:"reference"`
	Date       string `json:"date"`
}

func parseCoverLetterMeta(raw json.RawMessage) (*CoverLetterMeta, error) {
	v, ok, err := jsonArg(raw)
	if err != nil {
		return nil, fmt.Errorf("cover_letter_meta: %w", err)
	}
	if !ok {
		return &CoverLetterMeta{}, nil
	}
	var m CoverLetterMeta
	if err := json.Unmarshal(v, &m); err != nil {
		return nil, fmt.Errorf("cover_letter_meta: %w", err)
	}
	return &m, nil
}

// nowFunc is the clock the letter date reads; tests pin it for deterministic PDFs.
var nowFunc = time.Now

var deMonths = [...]string{"Januar", "Februar", "März", "April", "Mai", "Juni", "Juli", "August", "September", "Oktober", "November", "Dezember"}

// letterDate formats the letter date: DD. Month YYYY for de, Month DD, YYYY for en.
func letterDate(lang string, t time.Time) string {
	if lang == "de" {
		return fmt.Sprintf("%02d. %s %d", t.Day(), deMonths[int(t.Month())-1], t.Year())
	}
	return fmt.Sprintf("%s %d, %d", t.Month().String(), t.Day(), t.Year())
}

// typstStr renders a Typst string literal.
func typstStr(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", " ").Replace(s) + `"`
}

// signatureMatchesPinned reports whether r.Signature names the pinned on-file
// signature asset: either the Cloudinary public id in the URL, or a local file
// whose sha256 equals the embedded signature. Nothing is fetched.
func signatureMatchesPinned(r *Resume) bool {
	s := strings.TrimSpace(r.Signature)
	if s == "" {
		return false
	}
	if strings.Contains(s, signaturePublicID) {
		return true
	}
	if b, err := os.ReadFile(s); err == nil && sha256Hex(string(b)) == signatureSHA {
		return true
	}
	return false
}

var jdCompanyRe = regexp.MustCompile(`(?mi)^\s*(?:company|firma|unternehmen|employer)\s*:\s*(.+?)\s*$`)

// companyFromJD reads an explicit "Company: X" / "Firma: X" line from the
// posting; it never guesses a company from prose.
func companyFromJD(jd string) string {
	if m := jdCompanyRe.FindStringSubmatch(jd); len(m) > 1 {
		return strings.TrimSpace(m[1])
	}
	return ""
}

var salutationRe = regexp.MustCompile(`(?i)^(dear|sehr geehrte|hallo|guten tag|hi\b|liebe)`)
var closingRe = regexp.MustCompile(`(?i)^(mit freundlichen grüßen|freundliche grüße|sincerely|kind regards|best regards|yours faithfully|yours sincerely|regards)\b`)

type letterParts struct {
	Salutation string
	Body       []string
	Closing    string
	TypedName  string
}

// splitLetter separates a cover-letter body into salutation, paragraphs and a
// closing/signature block. A caller letter that already opens with a salutation
// or ends with a closing keeps its text verbatim; missing pieces are supplied
// by the formal template.
func splitLetter(cl string) letterParts {
	var p letterParts
	norm := strings.ReplaceAll(cl, "\r\n", "\n")
	paras := strings.Split(norm, "\n\n")
	out := make([]string, 0, len(paras))
	for _, s := range paras {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	if len(out) > 0 && salutationRe.MatchString(out[0]) {
		lines := strings.SplitN(out[0], "\n", 2)
		p.Salutation = strings.TrimSpace(lines[0])
		if len(lines) > 1 && strings.TrimSpace(lines[1]) != "" {
			out[0] = strings.TrimSpace(lines[1])
		} else {
			out = out[1:]
		}
	}
	if len(out) > 0 {
		last := out[len(out)-1]
		lines := strings.Split(last, "\n")
		for i, ln := range lines {
			if closingRe.MatchString(strings.TrimSpace(ln)) {
				p.Closing = strings.TrimSpace(ln)
				rest := strings.TrimSpace(strings.Join(lines[i+1:], "\n"))
				p.TypedName = strings.TrimSpace(strings.ReplaceAll(rest, "\n", " "))
				if i == 0 {
					out = out[:len(out)-1]
				} else {
					out[len(out)-1] = strings.TrimSpace(strings.Join(lines[:i], "\n"))
				}
				break
			}
		}
	}
	p.Body = out
	return p
}

// coverLetterTypst renders a formal one-page letter that matches cv.typ
// typography (Libertinus Serif, same ink/hairline palette, A4, same margins
// and paragraph leading): sender block, date, recipient block, subject line,
// salutation, body paragraphs, formal closing, embedded signature + typed name.
func coverLetterTypst(r *Resume, cl, lang string, meta *CoverLetterMeta, jd string, sig bool) string {
	if meta == nil {
		meta = &CoverLetterMeta{}
	}
	parts := splitLetter(cl)
	tr := func(en, de string) string {
		if lang == "de" {
			return de
		}
		return en
	}
	salutation := parts.Salutation
	if salutation == "" {
		salutation = tr("Dear Hiring Manager,", "Sehr geehrte Damen und Herren,")
	}
	closing := parts.Closing
	if closing == "" {
		closing = tr("Sincerely,", "Mit freundlichen Grüßen,")
	}
	typed := parts.TypedName
	if typed == "" {
		typed = r.Name
	}
	date := strings.TrimSpace(meta.Date)
	if date == "" {
		date = letterDate(lang, nowFunc())
	}
	company := strings.TrimSpace(meta.Company)
	if company == "" {
		company = companyFromJD(jd)
	}
	role := pick(meta.Role, r.Title, r.Target)
	subject := strings.TrimSpace(meta.Subject)
	if subject == "" {
		if role != "" {
			subject = tr("Application: ", "Bewerbung: ") + role
		} else {
			subject = tr("Application", "Bewerbung")
		}
	}

	var b strings.Builder
	fmt.Fprintf(&b, "#set document(title: %s, author: %s)\n", typstStr(subject), typstStr(r.Name))
	b.WriteString("#set page(paper: \"a4\", margin: (top: 1.4cm, bottom: 1.4cm, left: 1.7cm, right: 1.7cm))\n")
	fmt.Fprintf(&b, "#set text(font: (\"Libertinus Serif\", \"New Computer Modern\"), size: 9.5pt, fill: rgb(\"#111827\"), lang: %s, hyphenate: false)\n", typstStr(tr("en", "de")))
	b.WriteString("#set par(leading: 0.5em, justify: true, first-line-indent: 0pt)\n\n")
	b.WriteString("#let muted = rgb(\"#4b5563\")\n#let headingInk = rgb(\"#1f2937\")\n#let hairline = rgb(\"#e5e7eb\")\n\n")

	// Sender block: name, location, email/phone/website; skip missing fields.
	b.WriteString("// sender\n")
	b.WriteString("#grid(columns: (1fr, auto), column-gutter: 12pt, align: (left + top, right + top))[\n")
	if r.Name != "" {
		fmt.Fprintf(&b, "  #text(size: 12pt, weight: \"bold\", fill: headingInk)[%s]\n", esc(r.Name))
	}
	if r.Location != "" {
		fmt.Fprintf(&b, "  #linebreak()\n  #text(size: 8.6pt, fill: muted)[%s]\n", esc(r.Location))
	}
	var contact []string
	if r.Email != "" {
		contact = append(contact, r.Email)
	}
	if r.Phone != "" {
		contact = append(contact, r.Phone)
	}
	if r.Site != "" {
		contact = append(contact, r.Site)
	}
	if len(contact) > 0 {
		fmt.Fprintf(&b, "  #linebreak()\n  #text(size: 8.6pt, fill: muted)[%s]\n", esc(strings.Join(contact, " · ")))
	}
	b.WriteString("][\n")
	fmt.Fprintf(&b, "  #text(size: 9pt, fill: muted)[%s]\n", esc(date))
	b.WriteString("]\n\n")

	// Recipient block: company, department, recipient; omit when empty.
	rec := make([]string, 0, 3)
	for _, l := range []string{company, strings.TrimSpace(meta.Department), strings.TrimSpace(meta.Recipient)} {
		if l != "" {
			rec = append(rec, l)
		}
	}
	if len(rec) > 0 {
		b.WriteString("// recipient\n")
		b.WriteString("#block[\n")
		for i, l := range rec {
			if i > 0 {
				b.WriteString("  #linebreak()\n")
			}
			fmt.Fprintf(&b, "  #text(size: 9.5pt)[%s]\n", esc(l))
		}
		b.WriteString("]\n\n")
	}

	// Subject line (and optional reference) over a hairline.
	b.WriteString("// subject\n")
	fmt.Fprintf(&b, "#text(size: 10.5pt, weight: \"bold\", fill: headingInk)[%s]\n", esc(subject))
	if ref := strings.TrimSpace(meta.Reference); ref != "" {
		fmt.Fprintf(&b, "#v(1pt)\n#text(size: 8.8pt, fill: muted)[%s]\n", esc(ref))
	}
	b.WriteString("#v(0.5pt)\n#line(length: 100%, stroke: 0.4pt + hairline)\n#v(4pt)\n\n")

	// Salutation and body paragraphs.
	fmt.Fprintf(&b, "%s\n\n", esc(salutation))
	for _, para := range parts.Body {
		para = strings.TrimSpace(strings.Join(strings.Fields(strings.ReplaceAll(para, "\n", " ")), " "))
		if para == "" {
			continue
		}
		fmt.Fprintf(&b, "%s\n\n", esc(para))
	}

	// Closing, embedded signature image, typed name.
	b.WriteString("#v(6pt)\n")
	fmt.Fprintf(&b, "%s\n", esc(closing))
	if sig {
		fmt.Fprintf(&b, "#v(2pt)\n#image(\"signature.png\", width: 4.5cm, alt: %s)\n", typstStr("Signature of "+r.Name))
	}
	if typed != "" {
		fmt.Fprintf(&b, "#v(2pt)\n#text(weight: \"bold\")[%s]\n", esc(typed))
	}
	return b.String()
}

func compileResume(in CompileInput) (*CompileOutput, error) {
	r, err := parseResume(in.ResumeJSON)
	if err != nil {
		return nil, fmt.Errorf("bad resume_json: %w", err)
	}
	lang := normalizeLang(in.Language, in.Filename)
	// The text block and the cover letter speak the CV's language too.
	tr := func(en, de string) string {
		if lang == "de" {
			return de
		}
		return en
	}
	log.Printf("compile_resume: resume shape: %s", shapeSummary(in.ResumeJSON))
	kws := keywords(in.JobDescription)
	matched := matches(r, kws)

	var sb strings.Builder
	sb.WriteString(tr("TAILORED RESUME", "ANGEPASSTER LEBENSLAUF") + "\n")
	sb.WriteString(strings.Repeat("=", 40) + "\n")
	fmt.Fprintf(&sb, "%s: %s\n", tr("Name", "Name"), r.Name)
	if r.Email != "" {
		fmt.Fprintf(&sb, "%s: %s\n", tr("Email", "E-Mail"), r.Email)
	}
	if r.Phone != "" {
		fmt.Fprintf(&sb, "%s: %s\n", tr("Phone", "Telefon"), r.Phone)
	}
	if r.Location != "" {
		fmt.Fprintf(&sb, "%s: %s\n", tr("Location", "Standort"), r.Location)
	}
	fmt.Fprintf(&sb, "\n%s: %s\n", tr("Summary", "Profil"), r.Summary)
	fmt.Fprintf(&sb, "\n%s: %s\n", tr("Skills", "Kenntnisse"), strings.Join(r.Skills, ", "))
	fmt.Fprintf(&sb, "\n%s:\n", tr("Experience", "Berufserfahrung"))
	for _, w := range r.Work {
		fmt.Fprintf(&sb, "  %s — %s (%s to %s)\n", w.Title, w.Company, w.Start, w.End)
		for _, b := range w.Bullets {
			fmt.Fprintf(&sb, "    - %s\n", b)
		}
	}
	fmt.Fprintf(&sb, "\n%s:\n", tr("Education", "Ausbildung"))
	for _, e := range r.Education {
		fmt.Fprintf(&sb, "  %s, %s (%s)\n", e.Degree, e.Institution, e.Year)
	}
	if len(matched) > 0 {
		fmt.Fprintf(&sb, "\n%s: %s\n", tr("Matched to posting", "Übereinstimmung mit der Ausschreibung"), strings.Join(matched, ", "))
	} else {
		fmt.Fprintf(&sb, "\n%s: %s\n", tr("Matched to posting", "Übereinstimmung mit der Ausschreibung"),
			tr("(no direct keyword overlap)", "(keine direkte Übereinstimmung)"))
	}

	first := "delivered strong results"
	if len(r.Work) > 0 && len(r.Work[0].Bullets) > 0 {
		first = r.Work[0].Bullets[0]
		if len(first) > 160 {
			first = first[:160] + "..."
		}
	}
	var cl string
	if c := strings.TrimSpace(in.CoverLetter); c != "" {
		// A caller-written letter wins over the generated boilerplate.
		cl = c
	} else if lang == "de" {
		cl = "Sehr geehrte Damen und Herren,\n\n"
		cl += "ich bewerbe mich auf die in Ihrer Ausschreibung beschriebene Stelle. Meine Kenntnisse in " +
			strings.Join(r.Skills, ", ") + " passen gut zu den Anforderungen"
		if len(matched) > 0 {
			cl += ", insbesondere " + strings.Join(matched, " und ")
		}
		cl += ".\n\nIn meiner letzten Position habe ich " + first + ".\n\n" +
			"Ich freue mich auf ein Gespräch darüber, wie ich Ihr Team unterstützen kann.\n\n" +
			"Mit freundlichen Grüßen,\n" + r.Name
	} else {
		cl = "Dear Hiring Manager,\n\n"
		cl += "I am writing to apply for the role described in your posting. My background in " +
			strings.Join(r.Skills, ", ") + " aligns well with the requirements"
		if len(matched) > 0 {
			cl += ", particularly " + strings.Join(matched, " and ")
		}
		cl += ".\n\nIn my most recent role I " + first + ".\n\n" +
			"I would welcome the chance to discuss how I can contribute to your team.\n\n" +
			"Sincerely,\n" + r.Name
	}

	out := &CompileOutput{
		Resume:            sb.String(),
		CoverLetter:       cl,
		UsedDefaultResume: false,
		SourceSHA256:      sha256Hex(in.ResumeJSON),
		SourceBytes:       len(in.ResumeJSON),
		CoverLetterSource: map[bool]string{true: "caller", false: "generated"}[strings.TrimSpace(in.CoverLetter) != ""],
	}
	// The ATS screen of the document that was just compiled, when the caller
	// gave a posting: the same formula score_resume reports in full.
	if strings.TrimSpace(in.JobDescription) != "" {
		sc := scoreResume(r, in.JobDescription)
		out.AtsScore, out.AtsBand = sc.Score, sc.Band
	}
	// Optional asset fields never fail the compile: nothing is fetched (the
	// compile is offline). An external basics.image / basics.signature URL is
	// skipped with a warning so the caller sees why it is not in the PDF.
	if r.Image != "" {
		out.Warnings = append(out.Warnings, "basics.image skipped (not fetched; offline compile): "+r.Image)
	}
	meta, merr := parseCoverLetterMeta(in.CoverLetterMeta)
	if merr != nil {
		return nil, merr
	}
	sigOK := signatureMatchesPinned(r)
	out.CoverLetterFormat = "formal"
	out.SignatureRendered = sigOK
	if sigOK {
		out.SignatureSHA256 = signatureSHA
	}
	if strings.TrimSpace(r.Signature) == "" {
		out.Warnings = append(out.Warnings, "basics.signature absent — formal cover letter rendered without signature")
	} else if !sigOK {
		out.Warnings = append(out.Warnings, "basics.signature skipped (does not match pinned signature asset; not fetched; offline compile): "+r.Signature)
	}
	if len(r.Work) == 0 {
		out.Warnings = append(out.Warnings, "resume_json has no work/experience entries — the Experience section is empty")
	}
	if len(r.Skills) == 0 {
		out.Warnings = append(out.Warnings, "resume_json has no skills entries — the Skills section is empty")
	}
	if r.Name == "" && len(r.Work) == 0 && len(r.Education) == 0 && len(r.Projects) == 0 {
		out.Warnings = append(out.Warnings, "resume_json parsed but no recognizable resume fields were mapped (expected a JSON Resume v1.0.0 document: basics/work/education/skills/projects)")
	}
	// Content-addressed cache: identical (job_description, resume_json) reuse the
	// cached PDFs instead of re-generating/re-writing them. The CV PDF is the
	// audited artifact (cv.typ + typeset + ATS); the cover is a simple PDF.
	activeKey = contentKey(in)
	defer func() { activeKey = "" }()
	resPath := filepath.Join(artifactsDir, activeKey+"-resume.pdf")
	covPath := filepath.Join(artifactsDir, activeKey+"-cover.pdf")
	if _, err := os.Stat(resPath); err == nil {
		out.ResumePDF = pdfLink(activeKey + "-resume.pdf")
	} else if rp, err := renderCV(r, in.JobDescription, lang); err == nil {
		out.ResumePDF = rp
	} else {
		out.PDFError = "resume pdf (audited): " + err.Error() + "; "
	}
	if _, err := os.Stat(covPath); err == nil {
		out.CoverLetterPDF = pdfLink(activeKey + "-cover.pdf")
	} else if cp, err := renderPDF("cover", coverLetterTypst(r, cl, lang, meta, in.JobDescription, sigOK)); err == nil {
		out.CoverLetterPDF = cp
	} else {
		out.PDFError += "cover pdf: " + err.Error() + "; "
	}
	return out, nil
}

// prepareResume resolves the effective resume document for a tool call: the
// gist named by github_handle (or gist_id), or an inline resume_json, with
// resume_overrides (merge patch) and resume_insert (prepend) applied on top.
// The effective document is written into in.ResumeJSON, so the compiled
// record, its sha256 and the artifact key all describe what was actually
// compiled. Returns provenance for the response, or a structured error.
func prepareResume(in *CompileInput) (*CompileOutput, *CompileOutput) {
	prov := &CompileOutput{GitHubHandle: in.GitHubHandle, SourceType: "inline"}
	if in.resumeJSONSet && strings.TrimSpace(in.ResumeJSON) == "" {
		return nil, &CompileOutput{Status: "error", Error: "resume_json was provided but is empty; omit it and pass github_handle", GitHubHandle: in.GitHubHandle, GistLookupStage: "input"}
	}
	if !in.resumeJSONSet {
		// en reads resume.json, de reads lebenslauf.json (from the same user
		// gist listing); an explicit filename overrides.
		in.Filename = resumeFilename(in.Language, in.Filename)
		s, gerr := resolveResumeFromGist(in.GitHubHandle, in.GistID, in.Filename, in.Refresh)
		if gerr != nil {
			log.Printf("resume source: gist lookup failed stage=%s handle=%q gist_id=%q: %s", gerr.Stage, in.GitHubHandle, in.GistID, gerr.Msg)
			return nil, &CompileOutput{Status: "error", Error: gerr.Msg, GitHubHandle: in.GitHubHandle, GistLookupStage: gerr.Stage}
		}
		in.ResumeJSON = s.Content
		prov.SourceType = "gist"
		prov.SourceGistID = s.GistID
		prov.FetchedAt = s.FetchedAt.UTC().Format(time.RFC3339)
		log.Printf("resume source: gist handle=%q gist_id=%s file=%s sha256=%s fetched_at=%s bytes=%d",
			s.Handle, s.GistID, s.Filename, s.SHA256[:12], s.FetchedAt.UTC().Format(time.RFC3339), len(s.Content))
	} else {
		log.Printf("resume source: inline resume_json_bytes=%d sha256=%s", len(in.ResumeJSON), sha256Hex(in.ResumeJSON)[:12])
	}
	eff, okKeys, insKeys, err := applyTailoring(in.ResumeJSON, in.ResumeOverrides, in.ResumeInsert)
	if err != nil {
		return nil, &CompileOutput{Status: "error", Error: "resume_overrides/resume_insert: " + err.Error(), GitHubHandle: in.GitHubHandle, GistLookupStage: "input"}
	}
	in.ResumeJSON = eff
	prov.OverridesApplied = okKeys
	prov.InsertedEntries = insKeys
	return prov, nil
}

// copyProvenance moves the resolved source fields onto a response.
func copyProvenance(dst, prov *CompileOutput) {
	dst.SourceType = prov.SourceType
	dst.SourceGistID = prov.SourceGistID
	dst.FetchedAt = prov.FetchedAt
	if len(prov.OverridesApplied) > 0 {
		dst.OverridesApplied = prov.OverridesApplied
	}
	if len(prov.InsertedEntries) > 0 {
		dst.InsertedEntries = prov.InsertedEntries
	}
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

func rpcErr(code int, msg string) map[string]any {
	return map[string]any{"code": code, "message": msg}
}

// toolError is an MCP tool-execution error: a normal result with isError set.
// A bad resume_json is the tool failing, not the method being unknown — it used
// to come back as JSON-RPC -32601 "method not found".
func toolError(text string) map[string]any {
	return map[string]any{
		"content": []map[string]string{{"type": "text", "text": text}},
		"isError": true,
	}
}

// handle dispatches one JSON-RPC method. It returns (result, nil) on success or
// (nil, rpcError) for protocol-level errors. Tool failures are results with
// isError set, never protocol errors.
// structuredJSON renders a structured tool result (CompileOutput, ScoreOutput)
// as the tool result text.
func structuredJSON(o any) string {
	b, _ := json.Marshal(o)
	return string(b)
}

func handle(method string, params json.RawMessage) (any, map[string]any) {
	switch method {
	case "initialize":
		pv := "2024-11-05"
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(params, &p)
		switch p.ProtocolVersion {
		case "2024-11-05", "2025-03-26", "2025-06-18":
			pv = p.ProtocolVersion
		}
		return map[string]any{
			"protocolVersion": pv,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "mcp-bountystash", "version": version},
			"instructions": "compile_resume needs only github_handle: the server resolves that GitHub user's resume.json " +
				"from their Gist (JSON Resume v1.0.0) and compiles it into an audited CV + cover-letter PDF. Optional: " +
				"job_description (tailor when given; the response carries ats_score / ats_band), language (\"en\" default reads " +
				"resume.json; \"de\" reads lebenslauf.json and renders the German CV with the portrait), gist_id, filename, " +
				"refresh (bypass the gist cache). Tailor without touching the gist: resume_overrides (merge patch, e.g. " +
				"{\"basics\":{\"label\":\"Engineering Manager\"}} moves the CV title between engineering, manager and finance " +
				"roles; null deletes a key), resume_insert (prepend work/project/skill entries), resume_json (a complete inline " +
				"resume instead of the gist), cover_letter (your own letter text). score_resume scores a resume against a " +
				"posting (0-100: keyword coverage, content, ATS structure, best practices) and lists the missing keywords — " +
				"call it before and after tailoring. The compiler is offline and never fetches URLs: basics.image is " +
				"skipped with a warning; basics.signature renders the pinned on-file signature image only when it matches " +
				"the embedded asset — do NOT try to fetch or open those URLs yourself.",
		}, nil
	case "tools/list":
		return toolsListResult{Tools: []map[string]any{
			{
				"name": "compile_resume",
				"description": "Compile a resume + cover letter for a GitHub user. Required: github_handle — the server resolves " +
					"that user's resume.json from their GitHub Gist (JSON Resume v1.0.0) and compiles it into an audited CV + " +
					"cover-letter PDF (cv.typ template, typeset page-budget + ATS read-back audits). Optional: job_description " +
					"(tailor when given; the response carries ats_score / ats_band), language (\"en\" default resume.json, \"de\" lebenslauf.json " +
					"with the German CV and portrait), gist_id (pick a specific gist), filename (default resume.json), refresh " +
					"(bypass the gist cache). Tailor without editing the gist: resume_overrides (merge patch, e.g. " +
					"{\"basics\":{\"label\":\"Engineering Manager\"}} to move the CV title between engineering, manager and finance " +
					"roles, or null to delete a key), resume_insert (prepend work / project / skill entries), resume_json (a " +
					"complete inline resume document instead of the gist), cover_letter (your own letter text instead of the " +
					"generated one). The compiler is offline: basics.image / basics.signature are skipped with a warning and " +
					"never fetched — do NOT fetch those URLs yourself.",
				"inputSchema": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"github_handle":     map[string]any{"type": "string", "description": "GitHub handle whose resume.json Gist to compile (e.g. \"shaoyanji\")."},
						"job_description":   map[string]any{"type": "string", "description": "Optional. The job posting text; when given the CV is tailored to it and the response carries ats_score / ats_band."},
						"language":          map[string]any{"type": "string", "enum": []string{"en", "de"}, "description": "Optional. Resume language: \"en\" (default, reads resume.json) or \"de\" (reads lebenslauf.json and renders the German CV with the portrait)."},
						"gist_id":           map[string]any{"type": "string", "description": "Optional. A specific Gist id to use instead of listing the handle's gists."},
						"filename":          map[string]any{"type": "string", "description": "Optional. Gist file name to read; default \"resume.json\"."},
						"refresh":           map[string]any{"type": "boolean", "description": "Optional. Bypass the gist cache and re-fetch from GitHub."},
						"resume_overrides":  map[string]any{"type": "object", "description": "Optional. JSON merge patch (RFC 7386) applied over the resolved resume: objects merge, null deletes a key, other values replace. E.g. {\"basics\":{\"label\":\"Engineering Manager\"}} changes the CV title line, {\"basics\":{\"summary\":\"...\"}} rewrites the profile. Applied to the gist copy in memory only — the gist is not modified. An object or a JSON-encoded string."},
						"resume_insert":     map[string]any{"type": "object", "description": "Optional. Entries prepended to array fields (work, projects, skills, education) or merged into objects, e.g. {\"projects\":[{...}]} puts a new project first (the CV shows the first six). An object or a JSON-encoded string."},
						"resume_json":       map[string]any{"type": "string", "description": "Optional. A complete inline JSON Resume document used instead of the gist (a tailored copy or hand-built variant). An object or a JSON-encoded string."},
						"cover_letter":      map[string]any{"type": "string", "description": "Optional. A finished cover letter body (plain text); replaces the generated boilerplate. Include your own salutation and sign-off (the formal letter layout supplies a default salutation/closing when absent)."},
						"cover_letter_meta": map[string]any{"type": "object", "description": "Optional. Formal letter metadata: company, recipient, department, role, subject, reference, date (e.g. \"27. Dezember 2026\" or \"December 27, 2026\"). Missing fields are derived from the resume/posting or omitted; never invent a person's name. An object or a JSON-encoded string."},
					},
					"required": []string{"github_handle"},
				},
			},
			{
				"name": "score_resume",
				"description": "Score a resume against a job description the way an ATS screen would: 0-100 with a breakdown — " +
					"keyword coverage of the posting's significant terms (45), content and measurable impact (20), ATS structure " +
					"(20), resume best practices (15) — plus the matched and missing keywords and per-rule findings. Deterministic " +
					"heuristic, no LLM: the same resume and posting always score the same. Same resolution as compile_resume " +
					"(github_handle gist, optional language/gist_id/filename/refresh, resume_overrides, resume_insert, resume_json). " +
					"Call it before and after tailoring to see what moved.",
				"inputSchema": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"github_handle":    map[string]any{"type": "string", "description": "GitHub handle whose resume.json Gist to score."},
						"job_description":  map[string]any{"type": "string", "description": "The job posting text the resume is scored against (required)."},
						"language":         map[string]any{"type": "string", "enum": []string{"en", "de"}, "description": "Optional. \"en\" (default) scores resume.json; \"de\" scores lebenslauf.json."},
						"gist_id":          map[string]any{"type": "string", "description": "Optional. A specific Gist id."},
						"filename":         map[string]any{"type": "string", "description": "Optional. Gist file name; default resume.json (lebenslauf.json for de)."},
						"refresh":          map[string]any{"type": "boolean", "description": "Optional. Bypass the gist cache."},
						"resume_overrides": map[string]any{"type": "object", "description": "Optional. JSON merge patch applied over the resume before scoring (same semantics as compile_resume)."},
						"resume_insert":    map[string]any{"type": "object", "description": "Optional. Entries prepended before scoring (same semantics as compile_resume)."},
						"resume_json":      map[string]any{"type": "string", "description": "Optional. A complete inline resume document to score instead of the gist."},
					},
					"required": []string{"github_handle", "job_description"},
				},
			},
			{
				"name":        "get_resume",
				"description": "Return the resume.json resolved from a GitHub user's Gist (JSON Resume v1.0.0, JSON text) — same resolution as compile_resume.",
				"inputSchema": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"github_handle": map[string]any{"type": "string", "description": "GitHub handle whose resume.json Gist to return."},
						"gist_id":       map[string]any{"type": "string", "description": "Optional. A specific Gist id."},
						"language":      map[string]any{"type": "string", "enum": []string{"en", "de"}, "description": "Optional. \"en\" (default) reads resume.json; \"de\" reads lebenslauf.json."},
						"filename":      map[string]any{"type": "string", "description": "Optional. Gist file name; default resume.json (lebenslauf.json for de)."},
						"refresh":       map[string]any{"type": "boolean", "description": "Optional. Bypass the gist cache."},
					},
					"required": []string{"github_handle"},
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
		}}, nil
	case "tools/call":
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, rpcErr(-32602, "invalid params: "+err.Error())
		}
		log.Printf("tools/call name=%q args_bytes=%d", p.Name, len(p.Arguments))
		switch p.Name {
		case "get_resume":
			var gi struct {
				GitHubHandle string `json:"github_handle"`
				GistID       string `json:"gist_id"`
				Language     string `json:"language"`
				Filename     string `json:"filename"`
				Refresh      bool   `json:"refresh"`
			}
			_ = json.Unmarshal(p.Arguments, &gi)
			giLang := normalizeLang(gi.Language, gi.Filename)
			src, gerr := resolveResumeFromGist(gi.GitHubHandle, gi.GistID, resumeFilename(giLang, gi.Filename), gi.Refresh)
			if gerr != nil {
				return toolError(structuredJSON(&CompileOutput{Status: "error", Error: gerr.Msg, GitHubHandle: gi.GitHubHandle, GistLookupStage: gerr.Stage})), nil
			}
			return toolResult(src.Content), nil
		case "compile_resume":
			var in CompileInput
			if err := json.Unmarshal(p.Arguments, &in); err != nil {
				log.Printf("compile_resume: bad arguments: %v", err)
				return toolError("bad arguments: " + err.Error()), nil
			}
			in.Language = normalizeLang(in.Language, in.Filename)
			prov, eo := prepareResume(&in)
			if eo != nil {
				return toolError(structuredJSON(eo)), nil
			}
			log.Printf("compile_resume: lang=%s jd_bytes=%d resume_json_bytes=%d has_image=%t has_signature=%t overrides=%v inserts=%v",
				in.Language, len(in.JobDescription), len(in.ResumeJSON),
				strings.Contains(in.ResumeJSON, `"image"`), strings.Contains(in.ResumeJSON, `"signature"`),
				prov.OverridesApplied, prov.InsertedEntries)
			out, err := compileResume(in)
			if err != nil {
				// Structured failure: parse_error + source sha of the payload —
				// never a silently substituted resume as if it matched.
				eo := &CompileOutput{
					Status:       "error",
					Error:        err.Error(),
					ParseError:   err.Error(),
					SourceSHA256: sha256Hex(in.ResumeJSON),
					SourceBytes:  len(in.ResumeJSON),
					GitHubHandle: in.GitHubHandle,
					Warnings:     []string{"resume_json was not compiled; no PDF was produced"},
				}
				copyProvenance(eo, prov)
				return toolError(structuredJSON(eo)), nil
			}
			out.Status = "ok"
			out.GitHubHandle = in.GitHubHandle
			copyProvenance(out, prov)
			return toolResult(structuredJSON(out)), nil
		case "score_resume":
			var in CompileInput
			if err := json.Unmarshal(p.Arguments, &in); err != nil {
				log.Printf("score_resume: bad arguments: %v", err)
				return toolError("bad arguments: " + err.Error()), nil
			}
			in.Language = normalizeLang(in.Language, in.Filename)
			prov, eo := prepareResume(&in)
			if eo != nil {
				return toolError(structuredJSON(&ScoreOutput{Status: "error", Error: eo.Error, GitHubHandle: eo.GitHubHandle, GistLookupStage: eo.GistLookupStage})), nil
			}
			if strings.TrimSpace(in.JobDescription) == "" {
				return toolError(structuredJSON(&ScoreOutput{Status: "error", Error: "job_description is required: the ATS score is a match against a posting", GitHubHandle: in.GitHubHandle, GistLookupStage: "input"})), nil
			}
			r, err := parseResume(in.ResumeJSON)
			if err != nil {
				so := &ScoreOutput{Status: "error", Error: "bad resume_json: " + err.Error(), ParseError: err.Error(), GitHubHandle: in.GitHubHandle}
				so.SourceSHA256, so.SourceType = sha256Hex(in.ResumeJSON), prov.SourceType
				return toolError(structuredJSON(so)), nil
			}
			so := scoreResume(r, in.JobDescription)
			so.GitHubHandle = in.GitHubHandle
			so.SourceType = prov.SourceType
			so.SourceGistID = prov.SourceGistID
			so.SourceSHA256 = sha256Hex(in.ResumeJSON)
			so.FetchedAt = prov.FetchedAt
			so.OverridesApplied = prov.OverridesApplied
			so.InsertedEntries = prov.InsertedEntries
			return toolResult(structuredJSON(so)), nil
		case "hello":
			var p2 struct {
				Name string `json:"name"`
			}
			_ = json.Unmarshal(p.Arguments, &p2)
			greeting := "hello"
			if p2.Name != "" {
				greeting = "hello, " + p2.Name
			}
			return toolResult(greeting), nil
		}
		return nil, rpcErr(-32602, "unknown tool: "+p.Name)
	case "ping":
		return map[string]any{}, nil
	case "resources/list":
		return map[string]any{"resources": []any{}}, nil
	case "prompts/list":
		return map[string]any{"prompts": []any{}}, nil
	case "logging/setLevel":
		return map[string]any{}, nil
	}
	return nil, rpcErr(-32601, "method not found")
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
	// Only the PDFs this server publishes are public; anything else in the
	// directory (.typ sources older versions wrote) is not an artifact.
	if !strings.HasSuffix(name, ".pdf") {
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

// newMux wires the routes; main() serves it and tests point httptest at it.
func newMux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/artifacts/", serveArtifact)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			// MCP Streamable HTTP: GET here means "open the SSE stream"
			// (Accept: text/event-stream). This server has no server-initiated
			// stream, so the spec answer is 405 Method Not Allowed — answering
			// 200 with a JSON body breaks strict clients (Gemini's custom MCP
			// connector among them).
			if strings.Contains(r.Header.Get("Accept"), "text/event-stream") {
				w.Header().Set("Allow", "POST")
				http.Error(w, "method not allowed: this endpoint has no SSE stream; POST JSON-RPC to /", http.StatusMethodNotAllowed)
				return
			}
			jsonResp(w, map[string]any{
				"service":    "mcp-bountystash",
				"status":     "ok",
				"version":    version,
				"how":        "POST JSON-RPC 2.0: initialize / tools/list / tools/call",
				"artifacts":  artifactsDir,
				"public_url": publicURL,
				"pipeline":   "cv.json -> cv.typ (typst --pdf-standard ua-1) -> typeset budget -> ATS read-back",
				"gc": map[string]any{
					"ttl":       artifactTTL.String(),
					"max_bytes": artifactMaxBytes,
					"interval":  gcInterval.String(),
				},
			}, 200)
			return
		}
		if r.Method == http.MethodDelete {
			w.Header().Set("Allow", "POST")
			http.Error(w, "method not allowed: sessions are not used (stateless server)", http.StatusMethodNotAllowed)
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
		// Notifications (notifications/initialized, notifications/cancelled, …)
		// carry no id and take no JSON-RPC response: 202 Accepted. They used to
		// fall through to -32601 "method not found".
		if strings.HasPrefix(req.Method, "notifications/") {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		log.Printf("rpc method=%s id=%s bytes=%d", req.Method, strings.TrimSpace(string(req.ID)), len(body))
		res, rerr := handle(req.Method, req.Params)
		if rerr != nil {
			jsonResp(w, map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": rerr}, 200)
			return
		}
		if res == nil {
			w.WriteHeader(204)
			return
		}
		jsonResp(w, map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": res}, 200)
	})
	return mux
}

func main() {
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	// GC tmpfs artifacts: once at start (tmpfs may hold files from a previous
	// run — it survives a restart) and then on a timer (artifactTTL / 96-ish).
	go func() {
		gcArtifacts(artifactTTL, artifactMaxBytes)
		t := time.NewTicker(gcInterval)
		defer t.Stop()
		for range t.C {
			gcArtifacts(artifactTTL, artifactMaxBytes)
		}
	}()
	http.ListenAndServe(":"+port, newMux())
}
