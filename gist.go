package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// The GitHub Gist is the resume's home: compile_resume resolves resume.json
// from a user's Gist by github_handle, so the caller never has to paste a
// resume payload (and a client-side URL scanner never sees basics.image).
//
// Resolution order: authenticated GitHub API (GITHUB_TOKEN / GH_TOKEN, or the
// gh CLI's stored token) first — shared-IP unauthenticated calls hit GitHub's
// 60/hour limit — then unauthenticated public access.
//
// A resolved resume is cached by (github_handle, gist_id, filename) with a
// short TTL; the cache entry keeps the API ETag and revalidates with
// If-None-Match, and callers can pass refresh=true to bypass it.

// githubAPIBase is the GitHub REST base URL (tests point it at an httptest server).
var githubAPIBase = "https://api.github.com"

// gistTTL is how long a resolved resume is trusted without revalidation.
var gistTTL = 5 * time.Minute

var (
	ghTokenOnce sync.Once
	ghTokenVal  string
)

// githubToken returns an API token if one is available on this host: env
// GITHUB_TOKEN / GH_TOKEN, else the gh CLI's stored token. "" = unauthenticated.
func githubToken() string {
	ghTokenOnce.Do(func() {
		if t := strings.TrimSpace(os.Getenv("GITHUB_TOKEN")); t != "" {
			ghTokenVal = t
			return
		}
		if t := strings.TrimSpace(os.Getenv("GH_TOKEN")); t != "" {
			ghTokenVal = t
			return
		}
		if out, err := exec.Command("gh", "auth", "token").Output(); err == nil {
			ghTokenVal = strings.TrimSpace(string(out))
		}
	})
	return ghTokenVal
}

// resetGitHubTokenForTest clears the cached token (tests only).
func resetGitHubTokenForTest() {
	ghTokenOnce = sync.Once{}
	ghTokenVal = ""
}

type gistFile struct {
	Filename  string `json:"filename"`
	RawURL    string `json:"raw_url"`
	Content   string `json:"content"`
	Truncated bool   `json:"truncated"`
}

type gistDoc struct {
	ID        string              `json:"id"`
	Files     map[string]gistFile `json:"files"`
	UpdatedAt string              `json:"updated_at"`
}

// gistError is a structured Gist lookup failure. Stage names the step that
// failed: input, fetch_gist, parse_gist, gist_not_found, rate_limited,
// no_resume_gist, file_missing, fetch_raw, empty_file.
type gistError struct {
	Stage string
	Msg   string
}

func (e *gistError) Error() string { return e.Msg }

// gistSource is a resolved resume.json with its provenance.
type gistSource struct {
	Handle    string
	GistID    string
	Filename  string
	Content   string
	SHA256    string
	FetchedAt time.Time
	ETag      string
}

var (
	gistMu      sync.Mutex
	gistCache   = map[string]*gistSource{}
	gistCounter int // number of upstream HTTP calls (tests assert on it)
)

func gistHTTP(rawurl, etag string) (status int, body []byte, newEtag string, err error) {
	req, err := http.NewRequest(http.MethodGet, rawurl, nil)
	if err != nil {
		return 0, nil, "", err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "resume-mcp")
	if t := githubToken(); t != "" {
		req.Header.Set("Authorization", "Bearer "+t)
	}
	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}
	resp, err := (&http.Client{Timeout: 20 * time.Second}).Do(req)
	if err != nil {
		return 0, nil, "", err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	gistMu.Lock()
	gistCounter++
	gistMu.Unlock()
	return resp.StatusCode, b, resp.Header.Get("ETag"), nil
}

// resolveResumeFromGist finds and fetches the resume.json Gist for a GitHub
// handle (or a specific gist_id) and returns it with provenance.
func resolveResumeFromGist(handle, gistID, filename string, refresh bool) (*gistSource, *gistError) {
	handle = strings.TrimSpace(handle)
	gistID = strings.TrimSpace(gistID)
	filename = strings.TrimSpace(filename)
	if filename == "" {
		filename = "resume.json"
	}
	if handle == "" && gistID == "" {
		return nil, &gistError{"input", "github_handle is required (or pass gist_id)"}
	}

	key := handle + "|" + gistID + "|" + filename
	gistMu.Lock()
	ent := gistCache[key]
	var etag string
	if ent != nil && !refresh {
		etag = ent.ETag
	}
	gistMu.Unlock()
	if ent != nil && !refresh && time.Since(ent.FetchedAt) < gistTTL {
		cp := *ent
		return &cp, nil
	}

	var apiURL string
	if gistID != "" {
		apiURL = githubAPIBase + "/gists/" + url.PathEscape(gistID)
	} else {
		apiURL = githubAPIBase + "/users/" + url.PathEscape(handle) + "/gists?per_page=100"
	}
	status, body, newEtag, err := gistHTTP(apiURL, etag)
	if err != nil {
		return nil, &gistError{"fetch_gist", "github api request failed: " + err.Error()}
	}
	switch status {
	case http.StatusNotModified:
		gistMu.Lock()
		ent.FetchedAt = time.Now()
		cp := *ent
		gistMu.Unlock()
		return &cp, nil
	case http.StatusOK:
	case http.StatusNotFound:
		return nil, &gistError{"gist_not_found", fmt.Sprintf("no gist found for %s", orElse(handle, gistID))}
	case http.StatusForbidden, http.StatusTooManyRequests:
		return nil, &gistError{"rate_limited", fmt.Sprintf("github api status %d%s", status,
			"; set GITHUB_TOKEN on the server to avoid the shared-IP limit")}
	default:
		return nil, &gistError{"fetch_gist", fmt.Sprintf("github api status %d", status)}
	}

	var g gistDoc
	if gistID != "" {
		if err := json.Unmarshal(body, &g); err != nil {
			return nil, &gistError{"parse_gist", err.Error()}
		}
	} else {
		var list []gistDoc
		if err := json.Unmarshal(body, &list); err != nil {
			return nil, &gistError{"parse_gist", err.Error()}
		}
		var best *gistDoc
		for i := range list {
			if _, ok := list[i].Files[filename]; ok {
				if best == nil || list[i].UpdatedAt > best.UpdatedAt {
					best = &list[i]
				}
			}
		}
		if best == nil {
			return nil, &gistError{"no_resume_gist", fmt.Sprintf("no gist with a %s file for %s", filename, handle)}
		}
		g = *best
	}

	file, ok := g.Files[filename]
	if !ok {
		for k, v := range g.Files {
			if strings.EqualFold(k, filename) {
				file, ok = v, true
				break
			}
		}
	}
	if !ok {
		return nil, &gistError{"file_missing", fmt.Sprintf("gist %s has no %s file", g.ID, filename)}
	}
	content := file.Content
	if file.Truncated || strings.TrimSpace(content) == "" {
		if file.RawURL == "" {
			return nil, &gistError{"fetch_raw", "gist file truncated and has no raw_url"}
		}
		st, rb, _, rerr := gistHTTP(file.RawURL, "")
		if rerr != nil || st != http.StatusOK {
			return nil, &gistError{"fetch_raw", fmt.Sprintf("raw_url fetch failed (status %d, %v)", st, rerr)}
		}
		content = string(rb)
	}
	content = strings.TrimSpace(content)
	if content == "" {
		return nil, &gistError{"empty_file", fmt.Sprintf("gist %s file %s is empty", g.ID, filename)}
	}
	sum := sha256.Sum256([]byte(content))
	src := &gistSource{
		Handle:    handle,
		GistID:    g.ID,
		Filename:  filename,
		Content:   content,
		SHA256:    hex.EncodeToString(sum[:]),
		FetchedAt: time.Now(),
		ETag:      newEtag,
	}
	gistMu.Lock()
	gistCache[key] = src
	gistMu.Unlock()
	cp := *src
	return &cp, nil
}

func orElse(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}

// resetGistCacheForTest clears the cache and the counter (tests only).
func resetGistCacheForTest() {
	gistMu.Lock()
	gistCache = map[string]*gistSource{}
	gistCounter = 0
	gistMu.Unlock()
}
