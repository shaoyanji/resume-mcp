package main

import (
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"
)

// The ATS score is a deterministic, explainable screen of a resume against a
// job description: every point comes from a rule that names itself in
// `findings`, so a caller can tell what to fix and why the number moved. It is
// an approximation of what an ATS keyword screen looks like, not a vendor
// score, and it never calls an LLM: the same resume + posting always scores
// the same.
const scoreMethodology = "Deterministic heuristic score (no LLM, same input -> same score): " +
	"45 keyword coverage of the posting's significant terms, 20 content and measurable impact, " +
	"20 ATS structure (contact, headings, dates, sections), 15 resume best practices. " +
	"Bands: 85+ strong, 70-84 solid, 50-69 needs work, below 50 weak."

type scoreFinding struct {
	Severity string `json:"severity"` // "critical" | "warning" | "info"
	Category string `json:"category"` // "keywords" | "content" | "format" | "best_practices"
	Message  string `json:"message"`
}

type scoreCategory struct {
	Name     string         `json:"name"`
	Score    int            `json:"score"`
	Max      int            `json:"max"`
	Findings []scoreFinding `json:"findings,omitempty"`
}

type ScoreOutput struct {
	Status          string          `json:"status"`
	Score           int             `json:"score"`
	Band            string          `json:"band"`
	JobTitle        string          `json:"job_title,omitempty"`
	Categories      []scoreCategory `json:"categories"`
	JobKeywords     []string        `json:"job_keywords"`
	MatchedKeywords []string        `json:"matched_keywords"`
	MissingKeywords []string        `json:"missing_keywords"`
	Methodology     string          `json:"methodology"`
	// Provenance of the document that was scored.
	GitHubHandle     string   `json:"github_handle,omitempty"`
	SourceType       string   `json:"source_type,omitempty"`
	SourceGistID     string   `json:"source_gist_id,omitempty"`
	SourceSHA256     string   `json:"source_sha256,omitempty"`
	FetchedAt        string   `json:"fetched_at,omitempty"`
	OverridesApplied []string `json:"overrides_applied,omitempty"`
	InsertedEntries  []string `json:"inserted_entries,omitempty"`
	Error            string   `json:"error,omitempty"`
	ParseError       string   `json:"parse_error,omitempty"`
	GistLookupStage  string   `json:"gist_lookup_stage,omitempty"`
}

// genericJDWords are posting words that carry no skill signal: a resume that
// lacks "senior" or "team" is not missing a keyword a screener looks for.
var genericJDWords = map[string]bool{
	"senior": true, "junior": true, "engineer": true, "engineering": true, "manager": true,
	"lead": true, "team": true, "teams": true, "role": true, "experience": true, "years": true,
	"strong": true, "ability": true, "skills": true, "work": true, "working": true,
	"knowledge": true, "company": true, "position": true, "requirements": true,
	"responsibilities": true, "including": true, "job": true, "candidate": true, "apply": true,
	"you": true, "will": true, "our": true, "your": true, "we": true, "their": true,
	"about": true, "who": true, "what": true, "looking": true, "join": true, "plus": true,
	"nice": true, "have": true, "must": true, "should": true, "good": true, "great": true,
	"well": true, "using": true, "used": true, "use": true, "new": true, "more": true,
	"other": true, "also": true, "help": true, "build": true, "develop": true, "design": true,
	"manage": true, "support": true, "drive": true, "own": true, "deliver": true,
	"ensure": true, "across": true, "within": true, "into": true, "from": true, "with": true,
	"that": true, "this": true, "these": true, "those": true, "than": true, "then": true,
	"when": true, "where": true, "which": true, "while": true, "based": true, "related": true,
	"field": true, "degree": true, "equivalent": true, "understanding": true,
	"familiarity": true, "proficiency": true, "preferred": true, "required": true,
	"minimum": true, "responsibility": true, "opportunity": true, "environment": true,
	// German posting gender markers: noise, never a skill.
	"m/f/d": true, "m/w/d": true, "w/m/d": true, "f/m/d": true, "m/f/x": true, "m/w/x": true,
}

// significantKeywords is the posting's keyword list with the recruiting filler
// removed, strongest first, capped so the score is not diluted by tail noise.
func significantKeywords(jd string) []string {
	out := make([]string, 0, 15)
	for _, k := range keywords(jd) {
		if genericJDWords[k] || utf8.RuneCountInString(k) < 2 {
			continue
		}
		out = append(out, k)
		if len(out) == 15 {
			break
		}
	}
	return out
}

var termReCache = map[string]*regexp.Regexp{}

// stem is a deliberately tiny suffix trimmer so "engineers" matches "engineer"
// and "budgeting" matches "budget". It is not a stemmer: it only shortens
// words that stay long enough, and both sides of a comparison get the same
// treatment.
func stem(w string) string {
	w = strings.ToLower(strings.TrimSpace(w))
	if strings.HasSuffix(w, "ies") && len(w)-3 >= 3 {
		return w[:len(w)-3] + "y"
	}
	for _, suf := range []string{"ing", "ed", "es", "s"} {
		if strings.HasSuffix(w, suf) && len(w)-len(suf) >= 4 {
			return w[:len(w)-len(suf)]
		}
	}
	return w
}

// corpusStems indexes the corpus tokens and their stems.
func corpusStems(corpus string) map[string]bool {
	stems := map[string]bool{}
	fields := strings.FieldsFunc(corpus, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '+' || r == '#' || r == '/' || r == '.')
	})
	for _, tok := range fields {
		stems[tok] = true
		stems[stem(tok)] = true
	}
	return stems
}

// termMatch reports whether the resume carries a posting term: a word-boundary
// hit, a stem hit ("engineers" ~ "engineer"), or — for a slash compound like
// "ci/cd" — every part.
func termMatch(text string, stems map[string]bool, term string) bool {
	if hasTerm(text, term) || stems[term] || stems[stem(term)] {
		return true
	}
	if strings.Contains(term, "/") {
		for _, part := range strings.Split(term, "/") {
			if part == "" {
				continue
			}
			if !hasTerm(text, part) && !stems[part] && !stems[stem(part)] {
				return false
			}
		}
		return true
	}
	return false
}

// hasTerm reports whether text (lowercase) carries term on a word boundary so
// "go" matches "go," and "Go" but not "government", and "c++" survives.
func hasTerm(text, term string) bool {
	re, ok := termReCache[term]
	if !ok {
		re = regexp.MustCompile(`(^|[^a-z0-9+#])` + regexp.QuoteMeta(term) + `([^a-z0-9+#]|$)`)
		termReCache[term] = re
	}
	return re.MatchString(text)
}

// resumeCorpus is every word a screener reads off the CV, lowercased: title,
// summary, work, education, skills, projects, languages.
func resumeCorpus(r *Resume) string {
	var b strings.Builder
	add := func(s string) {
		if s = strings.TrimSpace(s); s != "" {
			b.WriteString(strings.ToLower(s))
			b.WriteString("\n")
		}
	}
	add(r.Name)
	add(r.Title)
	add(r.Summary)
	add(r.Location)
	for _, w := range r.Work {
		add(w.Title)
		add(w.Company)
		for _, x := range w.Bullets {
			add(x)
		}
	}
	for _, e := range r.Education {
		add(e.Degree)
		add(e.Institution)
	}
	for _, s := range r.Skills {
		add(s)
	}
	for _, p := range r.Projects {
		add(p.Name)
		add(p.Summary)
	}
	add(r.Languages)
	return b.String()
}

// jobTitle is the first line of the posting: what the role is called.
func jobTitle(jd string) string {
	for _, line := range strings.Split(jd, "\n") {
		line = strings.TrimSpace(strings.TrimLeft(line, "#*-• "))
		if line == "" {
			continue
		}
		if utf8.RuneCountInString(line) > 90 {
			r := []rune(line)
			line = string(r[:90])
		}
		return line
	}
	return ""
}

var (
	digitRe      = regexp.MustCompile(`[0-9]`)
	pronounRe    = regexp.MustCompile(`(?i)\b(i|me|my|we|our|us)\b`)
	weakPhraseRe = regexp.MustCompile(`(?i)(responsible for|duties included|worked on|in charge of|helped with|assisted with)`)
	placeholderRe = regexp.MustCompile(`(?i)(lorem ipsum|\bTODO\b|\bTBD\b|\bXXX\b|\bN/A\b)`)
)

func bandFor(score int) string {
	switch {
	case score >= 85:
		return "strong"
	case score >= 70:
		return "solid"
	case score >= 50:
		return "needs work"
	default:
		return "weak"
	}
}

// scoreResume scores the parsed resume against the posting. The posting may be
// empty: the keyword category then scores zero and says why.
func scoreResume(r *Resume, jd string) *ScoreOutput {
	corpus := resumeCorpus(r)
	stems := corpusStems(corpus)
	var bullets []string
	for _, w := range r.Work {
		bullets = append(bullets, w.Bullets...)
	}
	out := &ScoreOutput{Status: "ok", Methodology: scoreMethodology, JobTitle: jobTitle(jd)}

	// ---- keywords (45) ----
	kwFindings := []scoreFinding{}
	jkw := significantKeywords(jd)
	matched := make([]string, 0, len(jkw))
	missing := make([]string, 0, len(jkw))
	for _, k := range jkw {
		if termMatch(corpus, stems, k) {
			matched = append(matched, k)
		} else {
			missing = append(missing, k)
		}
	}
	kwScore := 0
	if len(jkw) == 0 {
		kwFindings = append(kwFindings, scoreFinding{"critical", "keywords",
			"no job_description keywords to match: pass the posting text to score keyword coverage"})
	} else {
		kwScore = int(float64(45)*float64(len(matched))/float64(len(jkw)) + 0.5)
		cov := float64(len(matched)) / float64(len(jkw))
		if len(missing) > 0 {
			sev := "warning"
			if cov < 0.4 {
				sev = "critical"
			}
			shown := missing
			if len(shown) > 8 {
				shown = shown[:8]
			}
			kwFindings = append(kwFindings, scoreFinding{sev, "keywords",
				fmt.Sprintf("%d of %d posting keywords are missing from the resume: %s%s",
					len(missing), len(jkw), strings.Join(shown, ", "),
					map[bool]string{true: ", …", false: ""}[len(missing) > 8])})
		} else {
			kwFindings = append(kwFindings, scoreFinding{"info", "keywords",
				"every posting keyword appears in the resume"})
		}
	}
	out.JobKeywords, out.MatchedKeywords, out.MissingKeywords = jkw, matched, missing

	// ---- content (20) ----
	contentFindings := []scoreFinding{}
	contentScore := 0
	quantified := 0
	for _, b := range bullets {
		if digitRe.MatchString(b) {
			quantified++
		}
	}
	if len(bullets) == 0 {
		contentFindings = append(contentFindings, scoreFinding{"critical", "content",
			"no bullet points: the Experience section has nothing for a screener to read"})
	} else {
		qr := float64(quantified) / float64(len(bullets))
		contentScore += int(8*qr + 0.5)
		if qr < 0.5 {
			contentFindings = append(contentFindings, scoreFinding{"warning", "content",
				fmt.Sprintf("only %d of %d bullets carry a number, size or percentage; measurable results read stronger", quantified, len(bullets))})
		}
		if len(r.Work) > 0 {
			avg := float64(len(bullets)) / float64(len(r.Work))
			switch {
			case avg >= 2:
				contentScore += 4
			case avg >= 1:
				contentScore += 2
			default:
				contentFindings = append(contentFindings, scoreFinding{"warning", "content",
					"some roles have no bullets at all"})
			}
		}
	}
	sl := utf8.RuneCountInString(strings.TrimSpace(r.Summary))
	switch {
	case sl >= 200 && sl <= 800:
		contentScore += 4
	case sl > 0:
		contentScore += 2
		contentFindings = append(contentFindings, scoreFinding{"warning", "content",
			fmt.Sprintf("summary is %d characters; 200-800 reads best", sl)})
	default:
		contentFindings = append(contentFindings, scoreFinding{"critical", "content", "no summary"})
	}
	words := len(strings.Fields(corpus))
	switch {
	case words >= 300 && words <= 1500:
		contentScore += 4
	case words >= 150:
		contentScore += 2
		contentFindings = append(contentFindings, scoreFinding{"warning", "content",
			fmt.Sprintf("%d words: a two-page CV usually carries 300-1500", words)})
	default:
		contentFindings = append(contentFindings, scoreFinding{"critical", "content",
			fmt.Sprintf("%d words: the resume is thin", words)})
	}

	// ---- format (20) ----
	fmtFindings := []scoreFinding{}
	fmtScore := 0
	if strings.TrimSpace(r.Email) != "" {
		fmtScore += 4
	} else {
		fmtFindings = append(fmtFindings, scoreFinding{"critical", "format", "no email address"})
	}
	if strings.TrimSpace(r.Phone) != "" {
		fmtScore += 2
	} else {
		fmtFindings = append(fmtFindings, scoreFinding{"warning", "format", "no phone number"})
	}
	if strings.TrimSpace(r.Location) != "" {
		fmtScore += 2
	} else {
		fmtFindings = append(fmtFindings, scoreFinding{"warning", "format", "no location"})
	}
	if strings.TrimSpace(r.Site) != "" || len(r.Links) > 0 {
		fmtScore += 2
	} else {
		fmtFindings = append(fmtFindings, scoreFinding{"info", "format", "no site or profile link"})
	}
	if strings.TrimSpace(r.Title) != "" {
		fmtScore += 3
	} else {
		fmtFindings = append(fmtFindings, scoreFinding{"warning", "format",
			"no title (basics.label): the CV header falls back to \"Curriculum Vitae\""})
	}
	dated := 0
	for _, w := range r.Work {
		if strings.TrimSpace(w.Start) != "" {
			dated++
		}
	}
	if len(r.Work) > 0 && dated == len(r.Work) {
		fmtScore += 3
	} else if len(r.Work) > 0 {
		fmtFindings = append(fmtFindings, scoreFinding{"warning", "format",
			fmt.Sprintf("%d of %d roles have no start date", len(r.Work)-dated, len(r.Work))})
	}
	if len(r.Education) > 0 {
		fmtScore += 2
	} else {
		fmtFindings = append(fmtFindings, scoreFinding{"warning", "format", "no education entries"})
	}
	if len(r.Skills) > 0 {
		fmtScore += 2
	} else {
		fmtFindings = append(fmtFindings, scoreFinding{"critical", "format", "no skills"})
	}

	// ---- best practices (15) ----
	bpFindings := []scoreFinding{}
	bpScore := 0
	pron := 0
	weak := 0
	long, short := 0, 0
	for _, b := range bullets {
		if pronounRe.MatchString(b) {
			pron++
		}
		if weakPhraseRe.MatchString(b) {
			weak++
		}
		n := utf8.RuneCountInString(b)
		if n > 280 {
			long++
		}
		if n < 30 {
			short++
		}
	}
	if pron == 0 {
		bpScore += 4
	} else {
		bpFindings = append(bpFindings, scoreFinding{"warning", "best_practices",
			fmt.Sprintf("%d bullets use a first-person pronoun (I, my, we, our); bullets usually read as implied-subject", pron)})
	}
	if weak == 0 {
		bpScore += 3
	} else {
		bpFindings = append(bpFindings, scoreFinding{"warning", "best_practices",
			fmt.Sprintf("%d bullets use a weak phrase (responsible for, duties included, worked on)", weak)})
	}
	if len(bullets) > 0 {
		if long == 0 && (short == 0 || short*5 <= len(bullets)) {
			bpScore += 3
		} else {
			bpFindings = append(bpFindings, scoreFinding{"warning", "best_practices",
				fmt.Sprintf("%d bullets are over 280 characters and %d under 30", long, short)})
		}
	}
	over := 0
	for _, w := range r.Work {
		if len(w.Bullets) > 10 {
			over++
		}
	}
	if over == 0 {
		bpScore += 2
	} else {
		bpFindings = append(bpFindings, scoreFinding{"warning", "best_practices",
			fmt.Sprintf("%d roles carry more than 10 bullets", over)})
	}
	seenBullet := map[string]bool{}
	dup := 0
	for _, b := range bullets {
		k := strings.ToLower(strings.TrimSpace(b))
		if seenBullet[k] {
			dup++
		}
		seenBullet[k] = true
	}
	if dup == 0 {
		bpScore += 2
	} else {
		bpFindings = append(bpFindings, scoreFinding{"warning", "best_practices",
			fmt.Sprintf("%d duplicate bullets", dup)})
	}
	if !placeholderRe.MatchString(corpus) {
		bpScore += 1
	} else {
		bpFindings = append(bpFindings, scoreFinding{"critical", "best_practices",
			"placeholder text (TODO/TBD/XXX/N/A/lorem) is in the resume"})
	}

	out.Categories = []scoreCategory{
		{"keywords", kwScore, 45, kwFindings},
		{"content", contentScore, 20, contentFindings},
		{"format", fmtScore, 20, fmtFindings},
		{"best_practices", bpScore, 15, bpFindings},
	}
	out.Score = kwScore + contentScore + fmtScore + bpScore
	out.Band = bandFor(out.Score)
	return out
}
