package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// jsonArg decodes an argument that MCP clients send either as an inline JSON
// value (an object/array) or as a JSON-encoded string holding that JSON. Some
// clients (Gemini's connector among them) hand a structured value where the
// schema declared a string, and others stringify it; both mean the same thing.
func jsonArg(raw json.RawMessage) (json.RawMessage, bool, error) {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return nil, false, nil
	}
	if s[0] == '"' {
		var inner string
		if err := json.Unmarshal(raw, &inner); err != nil {
			return nil, false, err
		}
		inner = strings.TrimSpace(inner)
		if inner == "" || inner == "null" {
			return nil, false, nil
		}
		return json.RawMessage(inner), true, nil
	}
	return raw, true, nil
}

// decodeObject decodes one JSON object, keeping numbers as json.Number so a
// round-trip never rewrites them (2026 stays 2026, not 2.026e+03).
func decodeObject(raw json.RawMessage) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		return nil, err
	}
	if m == nil {
		return nil, fmt.Errorf("expected a JSON object")
	}
	return m, nil
}

// mergePatch applies an RFC 7386 merge patch to dst: objects merge
// recursively, null deletes a key, every other value (strings, numbers,
// arrays) replaces the value at that key. It returns the sorted top-level
// keys the patch touched.
func mergePatch(dst, patch map[string]any) []string {
	touched := make([]string, 0, len(patch))
	for k, v := range patch {
		touched = append(touched, k)
		if v == nil {
			delete(dst, k)
			continue
		}
		if pm, ok := v.(map[string]any); ok {
			sm, ok := dst[k].(map[string]any)
			if !ok || sm == nil {
				sm = map[string]any{}
			}
			mergePatch(sm, pm)
			dst[k] = sm
			continue
		}
		dst[k] = v
	}
	sort.Strings(touched)
	return touched
}

// insertEntries adds entries to a resume without rewriting its arrays: an
// array value is prepended to the existing array (the resume lists work and
// projects newest-first, and the CV template shows the first six projects, so
// a newly inserted entry must be first to be visible), an object merges into
// the existing object, and a scalar replaces. Returns the sorted keys touched.
func insertEntries(dst, ins map[string]any) []string {
	touched := make([]string, 0, len(ins))
	for k, v := range ins {
		touched = append(touched, k)
		if v == nil {
			continue
		}
		if arr, ok := v.([]any); ok {
			base, _ := dst[k].([]any)
			merged := make([]any, 0, len(arr)+len(base))
			merged = append(merged, arr...)
			merged = append(merged, base...)
			dst[k] = merged
			continue
		}
		if m, ok := v.(map[string]any); ok {
			sm, ok := dst[k].(map[string]any)
			if !ok || sm == nil {
				sm = map[string]any{}
			}
			insertEntries(sm, m)
			dst[k] = sm
			continue
		}
		dst[k] = v
	}
	sort.Strings(touched)
	return touched
}

// applyTailoring applies resume_overrides (merge patch) and then
// resume_insert (prepend) to a resume JSON document. Both are optional and
// may be empty; with neither, the base document is returned untouched.
func applyTailoring(base string, overrides, inserts json.RawMessage) (string, []string, []string, error) {
	if len(bytes.TrimSpace(overrides)) == 0 && len(bytes.TrimSpace(inserts)) == 0 {
		return base, nil, nil, nil
	}
	doc, err := decodeObject(json.RawMessage(base))
	if err != nil {
		return "", nil, nil, fmt.Errorf("the resume to tailor is not a JSON object: %w", err)
	}
	var okKeys, insKeys []string
	if len(bytes.TrimSpace(overrides)) > 0 {
		patch, err := decodeObject(overrides)
		if err != nil {
			return "", nil, nil, fmt.Errorf("resume_overrides: %w", err)
		}
		okKeys = mergePatch(doc, patch)
	}
	if len(bytes.TrimSpace(inserts)) > 0 {
		ins, err := decodeObject(inserts)
		if err != nil {
			return "", nil, nil, fmt.Errorf("resume_insert: %w", err)
		}
		insKeys = insertEntries(doc, ins)
	}
	out, err := json.Marshal(doc)
	if err != nil {
		return "", nil, nil, err
	}
	return string(out), okKeys, insKeys, nil
}
