package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// resultsJSON builds a search/recruiting-shaped CLI output with n entries in
// the given array key (results, trials, or sources).
func resultsJSON(t *testing.T, key string, n int) []byte {
	t.Helper()
	entries := make([]map[string]any, 0, n)
	for i := 0; i < n; i++ {
		entries = append(entries, map[string]any{
			"nct_id":     fmt.Sprintf("NCT%08d", i),
			"title":      fmt.Sprintf("Trial %d — a phase 2 study of drug X in condition Y", i),
			"phase":      "PHASE2",
			"status":     "RECRUITING",
			"enrollment": 120 + i,
		})
	}
	out, err := json.Marshal(map[string]any{
		"query": "diabetes",
		"count": n,
		key:     entries,
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// decode unmarshals compacted output for assertions.
func decode(t *testing.T, raw []byte) map[string]json.RawMessage {
	t.Helper()
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatalf("compacted output is not valid JSON: %v", err)
	}
	return obj
}

func entryCount(t *testing.T, obj map[string]json.RawMessage, key string) int {
	t.Helper()
	var list []json.RawMessage
	if err := json.Unmarshal(obj[key], &list); err != nil {
		t.Fatalf("%s not an array: %v", key, err)
	}
	return len(list)
}

func TestCompactForLLMTrimsLargeArrays(t *testing.T) {
	for _, key := range []string{"results", "trials", "sources"} {
		got := decode(t, compactForLLM(resultsJSON(t, key, maxEntriesForLLM+5)))
		if n := entryCount(t, got, key); n != maxEntriesForLLM {
			t.Errorf("%s: got %d entries, want %d", key, n, maxEntriesForLLM)
		}
		// The trim keeps the FIRST (most relevant) entries.
		var list []struct {
			NctID string `json:"nct_id"`
		}
		if err := json.Unmarshal(got[key], &list); err != nil {
			t.Fatal(err)
		}
		if list[0].NctID != "NCT00000000" || list[len(list)-1].NctID != fmt.Sprintf("NCT%08d", maxEntriesForLLM-1) {
			t.Errorf("%s: trim did not keep the first %d entries: first=%q last=%q", key, maxEntriesForLLM, list[0].NctID, list[len(list)-1].NctID)
		}
		// Unrelated fields survive.
		if _, ok := got["count"]; !ok {
			t.Errorf("%s: count dropped during compaction", key)
		}
	}
}

func TestCompactForLLMShortListUnchanged(t *testing.T) {
	raw := resultsJSON(t, "results", 10)
	if got := compactForLLM(raw); !bytes.Equal(got, raw) {
		t.Error("output with 10 results should pass through byte-identical (nothing to trim)")
	}
}

func TestCompactForLLMCompareNested(t *testing.T) {
	side := func(name string) json.RawMessage {
		out, err := json.Marshal(map[string]any{
			"name":   name,
			"trials": json.RawMessage(mustField(t, resultsJSON(t, "trials", maxEntriesForLLM+5), "trials")),
		})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	cmp, err := json.Marshal(map[string]any{
		"drug_a": side("aspirin"),
		"drug_b": side("ibuprofen"),
		"winner": "drug_a",
	})
	if err != nil {
		t.Fatal(err)
	}
	got := decode(t, compactForLLM(cmp))
	for _, k := range []string{"drug_a", "drug_b"} {
		sub := decode(t, got[k])
		if n := entryCount(t, sub, "trials"); n != maxEntriesForLLM {
			t.Errorf("%s.trials: got %d entries, want %d", k, n, maxEntriesForLLM)
		}
	}
	var winner string
	if err := json.Unmarshal(got["winner"], &winner); err != nil || winner != "drug_a" {
		t.Errorf("winner corrupted: %s err=%v", got["winner"], err)
	}
}

// mustField extracts one raw field from a JSON object.
func mustField(t *testing.T, raw []byte, key string) json.RawMessage {
	t.Helper()
	obj := decode(t, raw)
	f, ok := obj[key]
	if !ok {
		t.Fatalf("field %s missing", key)
	}
	return f
}

// TestCompactionFitsByteCap encodes the point of the trim: a huge results
// array (and a compare with two huge trials arrays) must fit under
// maxCLIJSONForPrompt after compaction, so the byte cap never cuts the JSON
// mid-array.
func TestCompactionFitsByteCap(t *testing.T) {
	if got := compactForLLM(resultsJSON(t, "results", 500)); len(got) >= maxCLIJSONForPrompt {
		t.Errorf("compacted results JSON is %d bytes, must stay under %d", len(got), maxCLIJSONForPrompt)
	}
	cmp, err := json.Marshal(map[string]any{
		"drug_a": json.RawMessage(resultsJSON(t, "trials", 500)),
		"drug_b": json.RawMessage(resultsJSON(t, "trials", 500)),
	})
	if err != nil {
		t.Fatal(err)
	}
	got := compactForLLM(cmp)
	if len(got) >= maxCLIJSONForPrompt {
		t.Errorf("compacted compare JSON is %d bytes, must stay under %d", len(got), maxCLIJSONForPrompt)
	}
	t.Logf("compacted compare JSON: %d bytes (cap %d)", len(got), maxCLIJSONForPrompt)
}

func TestCompactForLLMNoLargeArraysUnchanged(t *testing.T) {
	// risk/forecast-shaped output: factors stay whole, nothing to trim.
	raw := []byte(`{"nct_id":"NCT01234567","score":0.42,"level":"medium","factors":[{"name":"single site"},{"name":"small N"}]}`)
	if got := compactForLLM(raw); !bytes.Equal(got, raw) {
		t.Errorf("JSON without large arrays must be returned byte-identical\ngot:  %s\nwant: %s", got, raw)
	}
}

func TestCompactForLLMInvalidInputsUnchanged(t *testing.T) {
	for _, raw := range [][]byte{
		[]byte(`not json at all`),
		[]byte(`[1,2,3]`),                 // top level not an object
		[]byte(`{"results":"oops"}`),      // results not an array
		[]byte(`{"drug_a":"not-object"}`), // compare key not an object
	} {
		if got := compactForLLM(raw); !bytes.Equal(got, raw) {
			t.Errorf("input %q must pass through unchanged, got %q", raw, got)
		}
	}
}

func TestSynthesisPromptUsesCompactedJSON(t *testing.T) {
	prompt := synthesisPrompt("search", []string{"diabetes"}, resultsJSON(t, "results", maxEntriesForLLM+5))
	if !strings.Contains(prompt, "INPUT 1: diabetes") {
		t.Error("prompt missing the user input")
	}
	if !strings.Contains(prompt, fmt.Sprintf("NCT%08d", maxEntriesForLLM-1)) {
		t.Errorf("prompt missing entry %d (last kept entry)", maxEntriesForLLM-1)
	}
	if strings.Contains(prompt, fmt.Sprintf("NCT%08d", maxEntriesForLLM)) {
		t.Errorf("prompt contains entry %d, which should be trimmed", maxEntriesForLLM)
	}
	if !strings.Contains(prompt, "NOT medical or clinical advice") {
		t.Error("prompt missing the not-medical-advice instruction")
	}
	if !strings.Contains(prompt, `"not_advice"`) {
		t.Error("prompt missing the output schema")
	}
}

func TestParseSynthesis(t *testing.T) {
	text := "Here you go:\n```json\n" +
		`{"summary":"There are 30 recruiting phase 2 trials.","key_points":["30 trials found","largest enrollment 149"],"caveats":["registry-only signal"],"not_advice":""}` +
		"\n```"
	syn, err := parseSynthesis(text)
	if err != nil {
		t.Fatal(err)
	}
	if syn.Summary == "" || len(syn.KeyPoints) != 2 || len(syn.Caveats) != 1 {
		t.Errorf("unexpected parse: %+v", syn)
	}
	if syn.NotAdvice != defaultNotAdvice {
		t.Errorf("empty not_advice must be replaced with the default, got %q", syn.NotAdvice)
	}
	if _, err := parseSynthesis("no json here"); err == nil {
		t.Error("want error for output without JSON")
	}
	if _, err := parseSynthesis(`{"summary":""}`); err == nil {
		t.Error("want error for empty summary")
	}
	// Runaway lists are capped.
	long := make([]string, 20)
	for i := range long {
		long[i] = fmt.Sprintf("point %d", i)
	}
	enc, _ := json.Marshal(map[string]any{"summary": "s", "key_points": long, "caveats": long})
	syn, err = parseSynthesis(string(enc))
	if err != nil {
		t.Fatal(err)
	}
	if len(syn.KeyPoints) > 5 || len(syn.Caveats) > 8 {
		t.Errorf("lists not capped: key_points=%d caveats=%d", len(syn.KeyPoints), len(syn.Caveats))
	}
}

func TestParseSynthesisStripsFieldNameArtifacts(t *testing.T) {
	text := `{"summary":"Ten trials found.",` +
		`"key_points":["not_advice","10 trials are recruiting for diabetes","key_points","Caveats"],` +
		`"caveats":["caveats","model","Registry-only signal here.","Informational only — not medical advice."],` +
		`"not_advice":"Informational only — not medical advice."}`
	syn, err := parseSynthesis(text)
	if err != nil {
		t.Fatal(err)
	}
	if len(syn.KeyPoints) != 1 || syn.KeyPoints[0] != "10 trials are recruiting for diabetes" {
		t.Errorf("field-name artifacts must be stripped from key_points, got %v", syn.KeyPoints)
	}
	// "caveats"/"model" are field names, and the last caveat repeats the
	// not_advice line — only the real sentence survives.
	if len(syn.Caveats) != 1 || syn.Caveats[0] != "Registry-only signal here." {
		t.Errorf("artifacts/duplicate-of-not_advice must be stripped from caveats, got %v", syn.Caveats)
	}
}

func TestParseSynthesisDropsSingleTokenItems(t *testing.T) {
	text := `{"summary":"s.","key_points":["registry-only","Small sample sizes overall."],"caveats":[],"not_advice":"x"}`
	syn, err := parseSynthesis(text)
	if err != nil {
		t.Fatal(err)
	}
	if len(syn.KeyPoints) != 1 || syn.KeyPoints[0] != "Small sample sizes overall." {
		t.Errorf("spaceless single-token items must be dropped, got %v", syn.KeyPoints)
	}
}

func TestParseSynthesisDedupsRepeatedSentences(t *testing.T) {
	text := `{"summary":"s.","key_points":[],"caveats":["Small sample sizes.","small sample sizes","Registry data only."],"not_advice":"x"}`
	syn, err := parseSynthesis(text)
	if err != nil {
		t.Fatal(err)
	}
	if len(syn.Caveats) != 2 || syn.Caveats[0] != "Small sample sizes." || syn.Caveats[1] != "Registry data only." {
		t.Errorf("case/punctuation-equal duplicates must appear once, got %v", syn.Caveats)
	}
}

// ---- synthesis post-validation (anti-hallucination) --------------------------

// groundingSource mimics the live recruiting output that produced the "Við
// Norway" hallucination: Israel is present, Norway is not; enrollment 10 and
// the 10-of-4004 counts are real numbers.
var groundingSource = []byte(`{"query":"heart disease","total_matching":4004,"returned":10,` +
	`"trials":[{"id":"NCT06115980","title":"Xtrac O.S. Study","countries":["Israel"],"enrollment":10},` +
	`{"id":"NCT07476703","title":"Heart Study","countries":["United States","China","Egypt"],"enrollment":120}]}`)

func groundedSyn(summary string, keyPoints, caveats []string) *llmSynthesis {
	return &llmSynthesis{Summary: summary, KeyPoints: keyPoints, Caveats: caveats, NotAdvice: defaultNotAdvice}
}

func TestGroundSynthesisDropsHallucinatedCountry(t *testing.T) {
	// The live failure verbatim: a caveat citing a nonexistent Norwegian trial.
	syn := groundedSyn("Ten trials are recruiting.",
		[]string{"NCT06115980 enrolls 10 participants."},
		[]string{"Many studies have small sample sizes (e.g., Við Norway enrolling 10 participants)."})
	groundSynthesis(syn, groundingSource)
	if len(syn.Caveats) != 0 {
		t.Errorf("hallucinated-country caveat must be dropped, got %v", syn.Caveats)
	}
	if len(syn.KeyPoints) != 1 {
		t.Errorf("grounded key point must be kept, got %v", syn.KeyPoints)
	}
	if syn.GroundingNote == "" || !strings.Contains(syn.GroundingNote, "Norway") {
		t.Errorf("grounding note must name the unverified token, got %q", syn.GroundingNote)
	}
}

func TestGroundSynthesisDropsUnknownNCTAndNumber(t *testing.T) {
	syn := groundedSyn("Ten trials are recruiting.",
		[]string{"NCT99999999 is the largest trial.", "One trial enrolls 98765 patients."},
		nil)
	groundSynthesis(syn, groundingSource)
	if len(syn.KeyPoints) != 0 {
		t.Errorf("unknown NCT / number key points must be dropped, got %v", syn.KeyPoints)
	}
	for _, tok := range []string{"NCT99999999", "98765"} {
		if !strings.Contains(syn.GroundingNote, tok) {
			t.Errorf("grounding note missing token %q: %q", tok, syn.GroundingNote)
		}
	}
}

func TestGroundSynthesisKeepsGroundedClaims(t *testing.T) {
	syn := groundedSyn("Showing 10 of 4,004 matching trials; sites include Israel and the United States.",
		[]string{"NCT07476703 (China, Egypt) enrolls 120 participants.", "About 50% lack phase data."},
		[]string{"Registry-only signal."})
	groundSynthesis(syn, groundingSource)
	if len(syn.KeyPoints) != 2 || len(syn.Caveats) != 1 {
		t.Errorf("grounded content must survive: key_points=%v caveats=%v", syn.KeyPoints, syn.Caveats)
	}
	if syn.GroundingNote != "" {
		t.Errorf("fully grounded synthesis must carry no note, got %q", syn.GroundingNote)
	}
}

func TestGroundSynthesisFlagsSummaryWithoutDroppingIt(t *testing.T) {
	syn := groundedSyn("The U.S., China, and Norway lead the activity.", nil, nil)
	groundSynthesis(syn, groundingSource)
	if syn.Summary == "" {
		t.Error("summary must be kept (flagged, not dropped)")
	}
	if !strings.Contains(syn.GroundingNote, "summary") || !strings.Contains(syn.GroundingNote, "Norway") {
		t.Errorf("summary with ungrounded reference must be flagged, note = %q", syn.GroundingNote)
	}
}

// ---- LLM trial-field whitelist -----------------------------------------------

func TestCompactStripsNoiseFieldsFromTrials(t *testing.T) {
	raw := []byte(`{"returned":1,"trials":[{"id":"NCT01234567","title":"T","status":"RECRUITING",` +
		`"sponsor_class":"INDUSTRY","last_update":"2026-01-01","source":"clinicaltrials.gov","enrollment":50}]}`)
	got := decode(t, compactForLLM(raw))
	var list []map[string]json.RawMessage
	if err := json.Unmarshal(got["trials"], &list); err != nil {
		t.Fatal(err)
	}
	for _, noisy := range []string{"sponsor_class", "last_update", "source"} {
		if _, ok := list[0][noisy]; ok {
			t.Errorf("noise field %q must be stripped from the LLM copy", noisy)
		}
	}
	for _, keep := range []string{"id", "title", "status", "enrollment"} {
		if _, ok := list[0][keep]; !ok {
			t.Errorf("signal field %q must survive compaction", keep)
		}
	}
	// The client copy (input bytes) is untouched by design — compactForLLM
	// returns a new slice; the caller still holds the original.
	if !strings.Contains(string(raw), "sponsor_class") {
		t.Error("input mutated")
	}
}

// ---- pre-computed fact sheet -------------------------------------------------

// factSheetFixture mirrors the live recruiting output: 10 trials, none with
// results, one INDUSTRY sponsor among OTHERs, enrollments 10..100.
func factSheetFixture(t *testing.T) []byte {
	t.Helper()
	trials := make([]map[string]any, 0, 10)
	for i := 0; i < 10; i++ {
		tr := map[string]any{
			"id":            fmt.Sprintf("NCT%08d", i),
			"has_results":   false,
			"sponsor_class": "OTHER",
			"enrollment":    10 * (i + 1),
		}
		if i == 0 {
			tr["sponsor_class"] = "INDUSTRY"
		}
		trials = append(trials, tr)
	}
	raw, err := json.Marshal(map[string]any{
		"returned":       10,
		"total_matching": 4004,
		"phase_distribution": []map[string]any{
			{"label": "Not specified", "count": 5},
			{"label": "N/A", "count": 4},
			{"label": "Phase 4", "count": 1},
		},
		"trials": trials,
	})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestBuildFactSheetIncludesAggregates(t *testing.T) {
	sheet := buildFactSheet(factSheetFixture(t))
	for _, want := range []string{
		"PRE-COMPUTED FACTS",
		"- trials returned: 10",
		"- total matching: 4004",
		"- trials with results reported: 0 of 10",
		"- trials without results: 10 of 10",
		"- phase distribution: Not specified 5, N/A 4, Phase 4 1",
		"- enrollment range: 10 to 100",
		"- sponsor classes: OTHER 9, INDUSTRY 1",
	} {
		if !strings.Contains(sheet, want) {
			t.Errorf("fact sheet missing %q:\n%s", want, sheet)
		}
	}
}

func TestBuildFactSheetOmitsEmptyFields(t *testing.T) {
	// No phase_distribution / top_countries / enrollment / sponsor_class:
	// those lines must be absent entirely — never a "0" or "unknown" filler.
	raw := []byte(`{"returned":2,"trials":[{"id":"NCT00000001","has_results":true},{"id":"NCT00000002","has_results":false}]}`)
	sheet := buildFactSheet(raw)
	for _, absent := range []string{"phase distribution", "top countries", "enrollment range", "sponsor classes", "total matching"} {
		if strings.Contains(sheet, absent) {
			t.Errorf("empty field must omit its line, found %q in:\n%s", absent, sheet)
		}
	}
	if !strings.Contains(sheet, "- trials with results reported: 1 of 2") {
		t.Errorf("present fields must still be stated:\n%s", sheet)
	}
	// Nothing derivable at all -> no sheet, no header.
	for _, empty := range [][]byte{[]byte(`not json`), []byte(`{"note":"x"}`), []byte(`[1,2]`)} {
		if got := buildFactSheet(empty); got != "" {
			t.Errorf("input %q must yield an empty sheet, got %q", empty, got)
		}
	}
	// Rows without has_results must not produce a results-reported line built
	// on a partial count.
	partial := []byte(`{"trials":[{"id":"NCT00000001"},{"id":"NCT00000002","has_results":true}]}`)
	if got := buildFactSheet(partial); strings.Contains(got, "results reported") {
		t.Errorf("partial has_results coverage must omit the results lines, got %q", got)
	}
}

func TestBuildFactSheetSampleSizeIsTrialsNotParticipants(t *testing.T) {
	// compare: sample_size is the number of trials pulled per drug, not an
	// enrollment figure — without the clarifier the model states it as
	// "300 participants" (observed live).
	raw := []byte(`{"drug_a":{"query":"metformin","sample_size":300},"drug_b":{"query":"insulin","sample_size":300}}`)
	sheet := buildFactSheet(raw)
	for _, want := range []string{
		"- drug A trials sampled for this analysis (not participant count): 300",
		"- drug B trials sampled for this analysis (not participant count): 300",
	} {
		if !strings.Contains(sheet, want) {
			t.Errorf("fact sheet missing %q:\n%s", want, sheet)
		}
	}
	// Top-level sample_size carries the same clarifier.
	if got := buildFactSheet([]byte(`{"sample_size":25}`)); !strings.Contains(got, "- trials sampled for this analysis (not participant count): 25") {
		t.Errorf("top-level sample_size line missing:\n%s", got)
	}
	// No sample_size anywhere -> no sampled line.
	if got := buildFactSheet([]byte(`{"returned":2}`)); strings.Contains(got, "sampled") {
		t.Errorf("absent sample_size must omit its line, got %q", got)
	}
}

func TestSanitizeLLMErrorRedactsKey(t *testing.T) {
	key := "sk-super-secret-key-123"
	out := sanitizeLLMError("provider said: invalid key "+key+"\nline2\x07", key)
	if strings.Contains(out, key) {
		t.Error("key leaked through sanitizeLLMError")
	}
	if strings.ContainsAny(out, "\n\x07") {
		t.Error("control bytes survived sanitizeLLMError")
	}
}

func TestValidateModel(t *testing.T) {
	if m, e := validateModel("  deepseek/deepseek-chat  "); m != "deepseek/deepseek-chat" || e != "" {
		t.Errorf("trim failed: %q %q", m, e)
	}
	if _, e := validateModel("bad model"); e == "" {
		t.Error("whitespace inside model must be rejected")
	}
	if _, e := validateModel(strings.Repeat("a", 129)); e == "" {
		t.Error("over-long model must be rejected")
	}
	if m, e := validateModel(""); m != "" || e != "" {
		t.Error("empty model must be accepted as no-override")
	}
}

func TestProviderRegistry(t *testing.T) {
	want := []string{"anthropic", "openai", "gemini", "groq", "mistral", "deepseek", "zai", "moonshot", "qwen", "minimax", "xai", "openrouter"}
	if len(providers) != len(want) {
		t.Errorf("registry has %d providers, want %d", len(providers), len(want))
	}
	for _, name := range want {
		spec, ok := providers[name]
		if !ok {
			t.Errorf("provider %s missing from registry", name)
			continue
		}
		if !strings.HasPrefix(spec.BaseURL, "https://") {
			t.Errorf("provider %s BaseURL is not HTTPS: %s", name, spec.BaseURL)
		}
		if spec.DefaultModel == "" {
			t.Errorf("provider %s has no default model", name)
		}
	}
	if providers["anthropic"].Style != styleAnthropic {
		t.Error("anthropic must use the Anthropic wire format")
	}
}

// TestLLMSynthesizeStopReasonGuard covers the truncation guard end to end: the
// provider registry is pointed at a stub that replays a canned body, so the
// response shape — not the network — decides the outcome.
func TestLLMSynthesizeStopReasonGuard(t *testing.T) {
	const goodJSON = `{"summary":"Thirty recruiting trials were found.","key_points":["30 trials found","largest enrollment 149"],"caveats":["registry-only signal"],"not_advice":""}`

	anthropicBody := func(stopReason, text string) string {
		b, err := json.Marshal(map[string]any{
			"stop_reason": stopReason,
			"content":     []map[string]any{{"type": "text", "text": text}},
		})
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	openAIBody := func(text string) string {
		b, err := json.Marshal(map[string]any{
			"choices": []map[string]any{{"message": map[string]any{"content": text}}},
		})
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}

	tests := []struct {
		name     string
		provider string
		body     string
		wantErr  string // substring; "" means success expected
	}{
		{
			name:     "anthropic truncated by token limit",
			provider: "anthropic",
			// Cut mid-JSON, exactly as a max_tokens stop leaves it.
			body:    anthropicBody("max_tokens", `{"summary":"Thirty recruiting tri`),
			wantErr: "cut off",
		},
		{
			name:     "anthropic truncated even when the JSON happens to parse",
			provider: "anthropic",
			body:     anthropicBody("max_tokens", goodJSON),
			wantErr:  "cut off",
		},
		{
			name:     "anthropic end_turn still succeeds",
			provider: "anthropic",
			body:     anthropicBody("end_turn", goodJSON),
		},
		{
			name:     "anthropic unparseable without truncation keeps the parse error",
			provider: "anthropic",
			body:     anthropicBody("end_turn", "sorry, no JSON here"),
			wantErr:  "unparseable synthesis",
		},
		{
			name:     "openai-style path unaffected",
			provider: "openai",
			body:     openAIBody(goodJSON),
		},
		{
			name:     "openai-style path ignores a stray stop_reason",
			provider: "openai",
			// An OpenAI-shaped body carrying the Anthropic field must not trip
			// the guard: the guard is scoped to the Anthropic branch.
			body: `{"stop_reason":"max_tokens","choices":[{"message":{"content":` + fmt.Sprintf("%q", goodJSON) + `}}]}`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			spec := providers[tc.provider]
			orig := spec
			spec.BaseURL = srv.URL
			providers[tc.provider] = spec
			defer func() { providers[tc.provider] = orig }()

			syn, err := llmSynthesize(context.Background(), tc.provider, "sk-test-key", "", "search", []string{"diabetes"}, []byte(`{"results":[]}`))
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("want success, got error: %v", err)
				}
				if syn == nil || syn.Summary == "" {
					t.Fatalf("want a parsed synthesis, got %+v", syn)
				}
				return
			}
			if err == nil {
				t.Fatalf("want error containing %q, got success: %+v", tc.wantErr, syn)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("want error containing %q, got %q", tc.wantErr, err.Error())
			}
			if kind := llmFailKindOf(err); kind != llmFailUnparseable {
				t.Errorf("want kind %q, got %q", llmFailUnparseable, kind)
			}
			if strings.Contains(err.Error(), "sk-test-key") {
				t.Errorf("error leaked the API key: %q", err.Error())
			}
		})
	}
}

// ---- enrollment zeros in the fact sheet --------------------------------------

// Live "diabetes" search: 4 of 126 rows carried enrollment 0 — three WITHDRAWN
// trials with an ACTUAL count of 0, and NCT01089192, whose registry record has
// no enrollment at all and which the CLI marshals as 0. The range stays over
// non-zero values (a fake 0 must not become the minimum), but the zeros must be
// stated instead of silently dropped.
func TestBuildFactSheetCountsZeroEnrollment(t *testing.T) {
	enrollments := []int{0, 5, 0, 120, 14673, 0, 0, 40}
	trials := make([]map[string]any, 0, len(enrollments))
	for i, e := range enrollments {
		trials = append(trials, map[string]any{"id": fmt.Sprintf("NCT%08d", i), "enrollment": e})
	}
	raw, err := json.Marshal(map[string]any{"returned": len(trials), "trials": trials})
	if err != nil {
		t.Fatal(err)
	}
	sheet := buildFactSheet(raw)
	want := "- enrollment range (non-zero): 5 to 14673; 4 trials report 0 or no enrollment"
	if !strings.Contains(sheet, want) {
		t.Errorf("fact sheet missing %q:\n%s", want, sheet)
	}
}

func TestBuildFactSheetNoZeroEnrollmentOmitsCount(t *testing.T) {
	sheet := buildFactSheet(factSheetFixture(t))
	if strings.Contains(sheet, "report 0 or no enrollment") {
		t.Errorf("zero count must be omitted when no row reports 0:\n%s", sheet)
	}
}

// ---- provider retry and the 5xx message --------------------------------------

// Live: a Gemini 503 ("model is currently experiencing high demand") got no
// retry, and the raw provider JSON reached the user inside the warning.
// 502/503/504 are retried once (the call has no side effects); a 5xx error is a
// fixed message without the body; a 4xx is not retried and keeps its sanitized
// body.
func TestLLMSynthesizeRetry(t *testing.T) {
	const goodJSON = `{"summary":"Thirty recruiting trials were found.","key_points":["30 trials found"],"caveats":["registry-only signal"],"not_advice":""}`
	okBody, err := json.Marshal(map[string]any{
		"choices": []map[string]any{{"message": map[string]any{"content": goodJSON}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	const busyBody = `{"error":{"code":503,"message":"The model is currently experiencing high demand. Please try again later.","status":"UNAVAILABLE"}}`
	const badBody = `{"error":{"code":400,"message":"API key not valid. Please pass a valid API key.","status":"INVALID_ARGUMENT"}}`

	origWait := llmRetryWait
	llmRetryWait = 10 * time.Millisecond
	defer func() { llmRetryWait = origWait }()

	type reply struct {
		code int
		body string
	}
	tests := []struct {
		name     string
		replies  []reply // the last one repeats
		wantHits int
		wantErr  string // exact error; "" means success expected
	}{
		{name: "503 then 200 succeeds on the retry", replies: []reply{{503, busyBody}, {200, string(okBody)}}, wantHits: 2},
		{name: "502 then 200 succeeds on the retry", replies: []reply{{502, "bad gateway"}, {200, string(okBody)}}, wantHits: 2},
		{name: "504 then 200 succeeds on the retry", replies: []reply{{504, "gateway timeout"}, {200, string(okBody)}}, wantHits: 2},
		{name: "503 twice gives the fixed message", replies: []reply{{503, busyBody}}, wantHits: 2,
			wantErr: "provider returned HTTP 503 (temporarily unavailable)"},
		{name: "500 is not retried and hides the body", replies: []reply{{500, busyBody}}, wantHits: 1,
			wantErr: "provider returned HTTP 500 (temporarily unavailable)"},
		{name: "400 is not retried and keeps the sanitized body", replies: []reply{{400, badBody}}, wantHits: 1,
			wantErr: "provider returned HTTP 400: " + badBody},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			hits := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				rp := tc.replies[len(tc.replies)-1]
				if hits < len(tc.replies) {
					rp = tc.replies[hits]
				}
				hits++
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(rp.code)
				_, _ = w.Write([]byte(rp.body))
			}))
			defer srv.Close()

			spec := providers["openai"]
			orig := spec
			spec.BaseURL = srv.URL
			providers["openai"] = spec
			defer func() { providers["openai"] = orig }()

			syn, err := llmSynthesize(context.Background(), "openai", "sk-test-key", "", "search", []string{"diabetes"}, []byte(`{"results":[]}`))
			if hits != tc.wantHits {
				t.Errorf("provider hit %d times, want %d", hits, tc.wantHits)
			}
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("want success, got error: %v", err)
				}
				if syn == nil || syn.Summary == "" {
					t.Fatalf("want a parsed synthesis, got %+v", syn)
				}
				return
			}
			if err == nil {
				t.Fatalf("want error %q, got success", tc.wantErr)
			}
			if err.Error() != tc.wantErr {
				t.Errorf("error = %q, want %q", err.Error(), tc.wantErr)
			}
			if strings.Contains(tc.wantErr, "temporarily unavailable") {
				for _, leak := range []string{"high demand", "UNAVAILABLE", "{"} {
					if strings.Contains(err.Error(), leak) {
						t.Errorf("5xx error leaked provider body text %q: %q", leak, err.Error())
					}
				}
			}
		})
	}
}

// ---- Haiku 5.5 default, thinking disabled, robust Anthropic parse ----------

func TestAnthropicDefaultModelIsSonnet56(t *testing.T) {
	if got := providers["anthropic"].DefaultModel; got != "claude-sonnet-5-6" {
		t.Errorf("anthropic default = %q, want claude-sonnet-5-6", got)
	}
	found := false
	for _, m := range providers["anthropic"].Models {
		if m == "claude-haiku-4-5" {
			found = true
		}
	}
	if !found {
		t.Error("claude-haiku-4-5 must stay in the model list for BYOK users")
	}
}

// TestGeminiAndOpenAIModelListsAreTheMeasuredOnes pins the suggestion order the
// page shows (via /config.json). Measured 2026-11-23 with minimal JSON
// requests: gemini-3.5-flash-lite answered 6 of 8, gemini-3.8-flash 2 of 8,
// gemini-3.6-flash 1 of 3 (every miss HTTP 503 "high demand"), so the gemini
// list is ordered by that count; gpt-6-luna, gpt-6.2-sol, gpt-6.1-terra and
// gpt-6.2-astra each answered 3 of 3, and gpt-6.1-luna / gpt-6.2-luna do not
// exist (HTTP 404). Re-measured 2026-11-24: gemini-4-hydrogen answered 10 of
// 10 (reasoning_effort "low"), so it leads the list.
// 2026-12-25: gemini-helium added after flash-lite (1 of 10 answered; hydrogen 2
// of 5 and 3.8-flash 0 of 5 the same morning). Re-measure before reordering.
func TestGeminiAndOpenAIModelListsAreTheMeasuredOnes(t *testing.T) {
	want := map[string][]string{
		"gemini":    {"gemini-4-hydrogen", "gemini-3.5-flash-lite", "gemini-helium", "gemini-3.8-flash", "gemini-3.6-flash"},
		"openai":    {"gpt-6.2-sol", "gpt-6-luna", "gpt-6.2-astra", "gpt-6.1-terra"},
		"anthropic": {"claude-sonnet-5-6", "claude-haiku-5-5", "claude-opus-5-6", "claude-haiku-4-5"},
	}
	for name, w := range want {
		got := providers[name].Models
		if strings.Join(got, ",") != strings.Join(w, ",") {
			t.Errorf("%s models = %v, want %v", name, got, w)
		}
	}
}

// goodSynthJSON is a minimal valid synthesis for the stub-server tests below.
const goodSynthJSON = `{"summary":"Thirty recruiting trials were found.","key_points":["30 trials found","largest enrollment 149"],"caveats":["registry-only signal"],"not_advice":""}`

// anthropicStub serves body for every request and returns the last request body.
func anthropicStub(t *testing.T, body string) (restore func(), lastReq *[]byte) {
	t.Helper()
	var got []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	orig := providers["anthropic"]
	spec := orig
	spec.BaseURL = srv.URL
	providers["anthropic"] = spec
	return func() { providers["anthropic"] = orig; srv.Close() }, &got
}

func TestAnthropicRequestThinkingPerModel(t *testing.T) {
	tests := []struct {
		model        string
		wantThinking bool
	}{
		{"", false}, // blank -> default claude-sonnet-5-6 (thinking left on)
		{"claude-haiku-5-5", true},
		{"claude-sonnet-5-5", false},
		{"claude-sonnet-5-6", false}, // 5.6 answers HTTP 400 to thinking disabled
		{"claude-opus-5-6", false},
		{"claude-haiku-4-5", false},
	}
	for _, tc := range tests {
		t.Run(tc.model, func(t *testing.T) {
			restore, req := anthropicStub(t, `{"stop_reason":"end_turn","content":[{"type":"text","text":`+fmt.Sprintf("%q", goodSynthJSON)+`}]}`)
			defer restore()
			if _, err := llmSynthesize(context.Background(), "anthropic", "sk-test-key", tc.model, "search", []string{"diabetes"}, []byte(`{"results":[]}`)); err != nil {
				t.Fatalf("llmSynthesize: %v", err)
			}
			s := string(*req)
			if has := strings.Contains(s, `"thinking":{"type":"disabled"}`); has != tc.wantThinking {
				t.Errorf("thinking disabled present = %v, want %v: %s", has, tc.wantThinking, s)
			}
			if !tc.wantThinking && strings.Contains(s, "thinking") {
				t.Errorf("request must not carry thinking: %s", s)
			}
			if strings.Contains(s, "temperature") {
				t.Errorf("request must not carry temperature: %s", s)
			}
		})
	}
}

func TestExtractChatTextAnthropicBlocks(t *testing.T) {
	tests := []struct {
		name, body, want string
	}{
		{"thinking block then text", `{"content":[{"type":"thinking","thinking":"hmm {x}"},{"type":"text","text":"{\"a\":1}"}]}`, `{"a":1}`},
		{"two text blocks concatenate", `{"content":[{"type":"text","text":"{\"a\":"},{"type":"text","text":"1}"}]}`, `{"a":1}`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			text, err := extractChatText(styleAnthropic, []byte(tc.body))
			if err != nil {
				t.Fatal(err)
			}
			if text != tc.want {
				t.Fatalf("text = %q, want %q", text, tc.want)
			}
			obj, ok := firstBalancedObject(text)
			if !ok || obj != `{"a":1}` {
				t.Fatalf("firstBalancedObject = %q, %v", obj, ok)
			}
		})
	}
}

func TestLLMSynthesizeAnthropicSplitTextBlocks(t *testing.T) {
	half := len(goodSynthJSON) / 2
	b, _ := json.Marshal(map[string]any{
		"stop_reason": "end_turn",
		"content": []map[string]any{
			{"type": "thinking", "thinking": "x"},
			{"type": "text", "text": goodSynthJSON[:half]},
			{"type": "text", "text": goodSynthJSON[half:]},
		},
	})
	restore, _ := anthropicStub(t, string(b))
	defer restore()
	syn, err := llmSynthesize(context.Background(), "anthropic", "sk-test-key", "", "search", []string{"diabetes"}, []byte(`{"results":[]}`))
	if err != nil {
		t.Fatalf("want success, got %v", err)
	}
	if syn.Summary == "" {
		t.Errorf("empty summary: %+v", syn)
	}
}

func TestFirstBalancedObject(t *testing.T) {
	tests := []struct {
		name, in, want string
		ok             bool
	}{
		{"brace inside string, then second object", `x {"a":"}"} y {"b":2}`, `{"a":"}"}`, true},
		{"escaped quote in string", `{"a":"q\" }"} tail`, `{"a":"q\" }"}`, true},
		{"nested", `pre {"a":{"b":1}} post`, `{"a":{"b":1}}`, true},
		{"unbalanced", `{"a":{"b":1}`, "", false},
		{"no brace", `no json here`, "", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := firstBalancedObject(tc.in)
			if got != tc.want || ok != tc.ok {
				t.Fatalf("firstBalancedObject(%q) = %q, %v; want %q, %v", tc.in, got, ok, tc.want, tc.ok)
			}
		})
	}
}
