package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func readFileBytes(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return b
}

func sha256Of(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// The formal template carries every letter block and matches cv.typ typography.
func TestFormalCoverLetterTypstBlocks(t *testing.T) {
	r := &Resume{
		Name: "Matt Ji", Email: "matt@example.com", Phone: "+49 123", Location: "Gutach, BW, DE",
		Site: "www.bountystash.com",
	}
	meta := &CoverLetterMeta{
		Company: "Acme GmbH", Recipient: "Recruiting Team", Department: "Platform",
		Role: "Senior Platform Engineer", Reference: "Ref-42", Date: "27. Dezember 2026",
	}
	cl := "Sehr geehrte Damen und Herren,\n\nIch bewerbe mich.\n\nMit freundlichen Grüßen,\nMatt Ji"
	typ := coverLetterTypst(r, cl, "de", meta, "", true)
	for _, want := range []string{
		`font: ("Libertinus Serif", "New Computer Modern")`,
		`fill: rgb("#111827")`,
		`rgb("#1f2937")`, `rgb("#4b5563")`, `rgb("#e5e7eb")`,
		"margin: (top: 1.4cm, bottom: 1.4cm, left: 1.7cm, right: 1.7cm)",
		"leading: 0.5em",
		"Matt Ji", "Gutach, BW, DE", `matt\@example.com`, "+49 123", "www.bountystash.com",
		"27. Dezember 2026",
		"Acme GmbH", "Platform", "Recruiting Team",
		"Bewerbung: Senior Platform Engineer", "Ref-42",
		"Sehr geehrte Damen und Herren,", "Ich bewerbe mich.",
		"Mit freundlichen Grüßen,",
		`image("signature.png", width: 4.5cm`,
	} {
		if !strings.Contains(typ, want) {
			t.Errorf("typst missing %q", want)
		}
	}
	// The closing appears once, not duplicated by the template.
	if n := strings.Count(typ, "Mit freundlichen Grüßen,"); n != 1 {
		t.Errorf("closing appears %d times, want 1", n)
	}
	// No signature when sig=false.
	typNoSig := coverLetterTypst(r, cl, "de", meta, "", false)
	if strings.Contains(typNoSig, "image(") {
		t.Errorf("signature image must not be embedded when sig=false")
	}
}

// English defaults: date, subject derived from resume title, salutation,
// closing, company from an explicit posting line; no recipient invented.
func TestEnglishFormalDefaults(t *testing.T) {
	oldNow := nowFunc
	nowFunc = func() time.Time { return time.Date(2026, time.December, 27, 12, 0, 0, 0, time.UTC) }
	t.Cleanup(func() { nowFunc = oldNow })

	r := &Resume{Name: "Ada Lovelace", Title: "Engineer", Email: "ada@example.com"}
	typ := coverLetterTypst(r, "I led the move to Kubernetes here.", "en", &CoverLetterMeta{}, "Company: Acme\nSenior role", false)
	for _, want := range []string{
		"December 27, 2026", "Application: Engineer", "Dear Hiring Manager,",
		"Sincerely,", "Acme", `ada\@example.com`, "Ada Lovelace",
	} {
		if !strings.Contains(typ, want) {
			t.Errorf("typst missing %q", want)
		}
	}
	if strings.Contains(typ, "// recipient") == false {
		t.Errorf("company-only recipient block missing")
	}
	// No company in the posting: no recipient block and no invented person.
	typ2 := coverLetterTypst(&Resume{Name: "Ada"}, "Body only.", "en", &CoverLetterMeta{}, "", false)
	if strings.Contains(typ2, "// recipient") {
		t.Errorf("recipient block rendered with no company/recipient data")
	}
	if strings.Contains(typ2, "Dear Mr") || strings.Contains(typ2, "Dear Ms") || strings.Contains(typ2, "Dear Dr") {
		t.Errorf("a recipient person was invented: %s", typ2)
	}
}

// The signature renders only for the pinned asset (Cloudinary public id or a
// local file with the pinned sha256); mismatches and absent values do not.
func TestSignatureMatchesPinned(t *testing.T) {
	if !signatureMatchesPinned(&Resume{Signature: "https://res.cloudinary.com/de1eajx01/image/upload/v1765739484/qa7exxxy8xvzzkmjgyxn.png"}) {
		t.Errorf("pinned Cloudinary URL did not match")
	}
	local := filepath.Join(t.TempDir(), "sig.png")
	if err := os.WriteFile(local, signaturePNG, 0644); err != nil {
		t.Fatal(err)
	}
	if !signatureMatchesPinned(&Resume{Signature: local}) {
		t.Errorf("local file with pinned sha256 did not match")
	}
	if signatureMatchesPinned(&Resume{Signature: "https://example.com/other.png"}) {
		t.Errorf("unrelated URL matched")
	}
	if signatureMatchesPinned(&Resume{}) {
		t.Errorf("empty signature matched")
	}
}

// Provenance fields and offline behaviour: a mismatched external signature URL
// is never fetched, and the pinned one renders without network access.
func TestCompileFormalCoverLetterSignatureAndNoFetch(t *testing.T) {
	defer withTempArtifacts(t)()
	oldNow := nowFunc
	nowFunc = func() time.Time { return time.Date(2026, time.December, 27, 0, 0, 0, 0, time.UTC) }
	t.Cleanup(func() { nowFunc = oldNow })

	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.Write(signaturePNG)
	}))
	defer srv.Close()

	// Pinned signature -> rendered.
	raw := jsonResumeVariant(t, "image")
	out, err := compileResume(CompileInput{JobDescription: "Senior Go engineer.", ResumeJSON: raw})
	if err != nil {
		t.Fatalf("compileResume: %v", err)
	}
	if out.CoverLetterFormat != "formal" || !out.SignatureRendered || out.SignatureSHA256 != signatureSHA {
		t.Errorf("provenance = format %q rendered %v sha %q", out.CoverLetterFormat, out.SignatureRendered, out.SignatureSHA256)
	}
	if out.PDFError != "" && !strings.Contains(out.PDFError, "typst not installed") {
		t.Fatalf("pdf_error: %s", out.PDFError)
	}

	// Mismatched URL -> omitted, warned, never fetched.
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatal(err)
	}
	m["basics"].(map[string]any)["signature"] = srv.URL + "/other.png"
	var sb strings.Builder
	enc := json.NewEncoder(&sb)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(m); err != nil {
		t.Fatal(err)
	}
	out2, err := compileResume(CompileInput{JobDescription: "Senior Go engineer.", ResumeJSON: sb.String()})
	if err != nil {
		t.Fatalf("compileResume(mismatch): %v", err)
	}
	if out2.SignatureRendered || out2.SignatureSHA256 != "" {
		t.Errorf("mismatched signature rendered: %+v", out2)
	}
	if hits != 0 {
		t.Errorf("external signature URL was fetched %d time(s)", hits)
	}
	joined := strings.Join(out2.Warnings, " | ")
	if !strings.Contains(joined, "basics.signature skipped") {
		t.Errorf("warnings = %v, want signature-skipped warning", out2.Warnings)
	}

	// Absent -> omitted, warned, not invented.
	out3, err := compileResume(CompileInput{JobDescription: "Senior Go engineer.", ResumeJSON: jsonResumeVariant(t, "image", "signature")})
	if err != nil {
		t.Fatalf("compileResume(absent): %v", err)
	}
	if out3.SignatureRendered {
		t.Errorf("signature rendered when absent")
	}
	if !strings.Contains(strings.Join(out3.Warnings, " | "), "basics.signature absent") {
		t.Errorf("warnings = %v, want signature-absent warning", out3.Warnings)
	}
}

// Deterministic PDF bytes with fixed SOURCE_DATE_EPOCH, and a live PDF
// read-back: letter text present and the signature embedded as an image.
func TestFormalCoverLetterPDFDeterministicAndReadsBack(t *testing.T) {
	oldNow := nowFunc
	nowFunc = func() time.Time { return time.Date(2026, time.December, 27, 0, 0, 0, 0, time.UTC) }
	t.Cleanup(func() { nowFunc = oldNow })

	defer withTempArtifacts(t)()
	meta := json.RawMessage(`{"company":"Acme GmbH","recipient":"Recruiting Team","role":"Senior Platform Engineer","date":"December 27, 2026"}`)
	in := CompileInput{JobDescription: "Senior Go engineer.", ResumeJSON: jsonResumeSample, CoverLetterMeta: meta}

	out1, err := compileResume(in)
	if err != nil {
		t.Fatalf("compileResume: %v", err)
	}
	if strings.Contains(out1.PDFError, "typst not installed") {
		t.Skipf("typst not installed; skipping PDF assertions (%s)", out1.PDFError)
	}
	if out1.PDFError != "" {
		t.Fatalf("pdf_error: %s", out1.PDFError)
	}
	if !strings.HasSuffix(out1.CoverLetterPDF, "-cover.pdf") {
		t.Fatalf("cover_letter_pdf = %q, want *-cover.pdf", out1.CoverLetterPDF)
	}
	pdf1 := readFileBytes(t, filepath.Join(artifactsDir, filepath.Base(out1.CoverLetterPDF)))
	if !strings.HasPrefix(string(pdf1), "%PDF-") {
		t.Fatalf("cover artifact is not a PDF")
	}

	// Fresh artifact dir, same input: the bytes must be identical.
	artifactsDir = t.TempDir()
	out2, err := compileResume(in)
	if err != nil {
		t.Fatalf("compileResume #2: %v", err)
	}
	if out2.PDFError != "" {
		t.Fatalf("pdf_error #2: %s", out2.PDFError)
	}
	pdf2 := readFileBytes(t, filepath.Join(artifactsDir, filepath.Base(out2.CoverLetterPDF)))
	if sha256Of(pdf1) != sha256Of(pdf2) {
		t.Errorf("cover PDF bytes differ between identical compiles: %s vs %s", sha256Of(pdf1), sha256Of(pdf2))
	}

	// Text read-back.
	pdfPath := filepath.Join(artifactsDir, filepath.Base(out2.CoverLetterPDF))
	if _, err := exec.LookPath("pdftotext"); err == nil {
		txt, err := exec.Command("pdftotext", pdfPath, "-").Output()
		if err != nil {
			t.Fatalf("pdftotext: %v", err)
		}
		s := string(txt)
		for _, want := range []string{
			"December 27, 2026", "Acme GmbH", "Recruiting Team",
			"Application: Senior Platform Engineer", "Sincerely,", "Matt Ji",
		} {
			if !strings.Contains(s, want) {
				t.Errorf("cover PDF text missing %q:\n%s", want, s)
			}
		}
	} else {
		t.Log("pdftotext not available; skipping cover PDF text read-back")
	}

	// Embedded signature image.
	if _, err := exec.LookPath("pdfimages"); err == nil {
		imgs, err := exec.Command("pdfimages", "-list", pdfPath).Output()
		if err != nil {
			t.Fatalf("pdfimages: %v", err)
		}
		lines := strings.Split(strings.TrimSpace(string(imgs)), "\n")
		if len(lines) < 3 {
			t.Errorf("cover PDF has no embedded image:\n%s", imgs)
		}
	} else {
		t.Log("pdfimages not available; skipping cover PDF image check")
	}
}
