package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"
)

// The two trials below are real objects measured live from the CLI's search
// output (fields trimmed to the ones the gate reads plus a few bystanders).
const trialPreterm = `{"id":"NCT03360539","title":"Nurse-Family Partnership Impact Evaluation in South Carolina","status":"COMPLETED","conditions":["Preterm Birth","Injuries","Maternal Behavior"],"interventions":["Nurse-Family Partnership"],"sponsor":"Harvard University","source":"clinicaltrials.gov"}`

const trialT2DM = `{"id":"NCT07437157","title":"A Study of Oral Agent X in Adults","status":"RECRUITING","conditions":["Type 2 Diabetes (T2DM)","Obesity"],"interventions":["Drug: Agent X"],"sponsor":"Example Pharma","source":"clinicaltrials.gov"}`

func searchJSON(t *testing.T, trials ...string) []byte {
	t.Helper()
	raw := []byte(`{"query":"q","count":` + itoa(len(trials)) + `,"results":[` + strings.Join(trials, ",") + `]}`)
	if !json.Valid(raw) {
		t.Fatalf("test fixture is not valid JSON: %s", raw)
	}
	return raw
}

func itoa(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

// gateResults decodes the gated output's results / filtered_out id lists.
func gateResults(t *testing.T, raw []byte) (kept, dropped []string, count int) {
	t.Helper()
	var out struct {
		Results []struct {
			ID string `json:"id"`
		} `json:"results"`
		FilteredOut []struct {
			ID string `json:"id"`
		} `json:"filtered_out"`
		FilteredCount int `json:"filtered_count"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("gated output is not valid JSON: %v", err)
	}
	for _, r := range out.Results {
		kept = append(kept, r.ID)
	}
	for _, r := range out.FilteredOut {
		dropped = append(dropped, r.ID)
	}
	return kept, dropped, out.FilteredCount
}

func TestRelevanceGateDropsOffTopicKeepsOnTopic(t *testing.T) {
	got := relevanceGate(searchJSON(t, trialPreterm, trialT2DM), "diabetes")
	kept, dropped, count := gateResults(t, got)
	if len(kept) != 1 || kept[0] != "NCT07437157" {
		t.Errorf("kept = %v, want [NCT07437157]", kept)
	}
	if len(dropped) != 1 || dropped[0] != "NCT03360539" {
		t.Errorf("filtered_out = %v, want [NCT03360539]", dropped)
	}
	if count != 1 {
		t.Errorf("filtered_count = %d, want 1", count)
	}
	// The kept trial must be byte-identical to the input entry (no mutation).
	var out map[string]json.RawMessage
	if err := json.Unmarshal(got, &out); err != nil {
		t.Fatal(err)
	}
	var list []json.RawMessage
	if err := json.Unmarshal(out["results"], &list); err != nil {
		t.Fatal(err)
	}
	if string(list[0]) != trialT2DM {
		t.Errorf("kept trial mutated:\ngot:  %s\nwant: %s", list[0], trialT2DM)
	}
}

func TestRelevanceGateEmptyQueryKeepsEverything(t *testing.T) {
	raw := searchJSON(t, trialPreterm, trialT2DM)
	for _, q := range []string{"", "   ", "in of to", "ab"} {
		if got := relevanceGate(raw, q); !bytes.Equal(got, raw) {
			t.Errorf("query %q: gate must be disabled (byte-identical pass-through)", q)
		}
	}
}

func TestRelevanceGateCaseInsensitive(t *testing.T) {
	for _, q := range []string{"DIABETES", "Diabetes", "type 2 DIABETES"} {
		_, dropped, _ := gateResults(t, relevanceGate(searchJSON(t, trialPreterm, trialT2DM), q))
		if len(dropped) != 1 || dropped[0] != "NCT03360539" {
			t.Errorf("query %q: filtered_out = %v, want [NCT03360539]", q, dropped)
		}
	}
}

func TestRelevanceGateNoDropsPassesThroughUnchanged(t *testing.T) {
	raw := searchJSON(t, trialT2DM)
	got := relevanceGate(raw, "diabetes")
	if !bytes.Equal(got, raw) {
		t.Error("no-drop result must be byte-identical (no filtered_out/filtered_count added)")
	}
}

func TestRelevanceGateOddShapesUnchanged(t *testing.T) {
	for _, raw := range [][]byte{
		[]byte(`not json`),
		[]byte(`[1,2,3]`),
		[]byte(`{"trials":[{"id":"x"}]}`), // no results key
		[]byte(`{"results":"oops"}`),      // results not an array
	} {
		if got := relevanceGate(raw, "diabetes"); !bytes.Equal(got, raw) {
			t.Errorf("input %q must pass through unchanged, got %q", raw, got)
		}
	}
	// An unparseable entry inside results is KEPT, never dropped.
	raw := []byte(`{"results":[{"title":42,"conditions":"bad-shape"}]}`)
	kept, dropped, _ := gateResults(t, relevanceGate(raw, "diabetes"))
	_ = kept
	if len(dropped) != 0 {
		t.Error("unparseable trial entry must be kept, not dropped")
	}
}

func TestRelevanceGateMatchesTitleAndInterventions(t *testing.T) {
	titleOnly := `{"id":"NCT1","title":"Metformin in Adults With Prediabetes","conditions":["Something Else"],"interventions":[]}`
	intervOnly := `{"id":"NCT2","title":"A Study","conditions":["Something Else"],"interventions":["Drug: Insulin glargine"]}`
	_, dropped, _ := gateResults(t, relevanceGate(searchJSON(t, titleOnly, intervOnly), "prediabetes insulin"))
	if len(dropped) != 0 {
		t.Errorf("title/intervention matches must be kept, dropped = %v", dropped)
	}
}

// trialIDOnly has an unrelated title and no conditions: the NCT ID is the only
// field that can match an NCT query.
const trialIDOnly = `{"id":"NCT07534098","title":"Unrelated Title","status":"RECRUITING","conditions":[],"interventions":[]}`

const trialOtherID = `{"id":"NCT00000001","title":"Unrelated Title","status":"RECRUITING","conditions":[],"interventions":[]}`

func TestRelevanceGateKeepsTrialMatchingNCTIDInQuery(t *testing.T) {
	for _, q := range []string{"NCT07534098", "nct07534098"} {
		kept, dropped, count := gateResults(t, relevanceGate(searchJSON(t, trialIDOnly), q))
		if len(dropped) != 0 || count != 0 {
			t.Errorf("query %q: dropped = %v, count = %d, want none", q, dropped, count)
		}
		if len(kept) != 1 || kept[0] != "NCT07534098" {
			t.Errorf("query %q: kept = %v, want [NCT07534098]", q, kept)
		}
	}
}

func TestRelevanceGateNCTIDQueryStillDropsOtherID(t *testing.T) {
	_, dropped, _ := gateResults(t, relevanceGate(searchJSON(t, trialOtherID), "NCT07534098"))
	if len(dropped) != 1 || dropped[0] != "NCT00000001" {
		t.Errorf("filtered_out = %v, want [NCT00000001]", dropped)
	}
}

func TestRelevanceGateIDDoesNotMatchTopicQuery(t *testing.T) {
	_, dropped, _ := gateResults(t, relevanceGate(searchJSON(t, trialIDOnly), "diabetes"))
	if len(dropped) != 1 || dropped[0] != "NCT07534098" {
		t.Errorf("filtered_out = %v, want [NCT07534098]", dropped)
	}
}

func TestRelevanceGateMixedNCTIDAndTopicQuery(t *testing.T) {
	kept, _, _ := gateResults(t, relevanceGate(searchJSON(t, trialIDOnly), "NCT07534098 diabetes"))
	if len(kept) != 1 || kept[0] != "NCT07534098" {
		t.Errorf("kept = %v, want [NCT07534098]", kept)
	}
}

// ---- phase_distribution normalization ----------------------------------------

// trialWithPhases builds a minimal trial row with the given phases (nil = the
// phases field is absent entirely, as in the live records that triggered the
// bug).
func trialWithPhases(id string, phases []string) string {
	if phases == nil {
		return `{"id":"` + id + `","title":"t","status":"RECRUITING"}`
	}
	enc, _ := json.Marshal(phases)
	return `{"id":"` + id + `","title":"t","status":"RECRUITING","phases":` + string(enc) + `}`
}

func phaseDist(t *testing.T, raw []byte) (entries []rankedEntry, sum int) {
	t.Helper()
	var out struct {
		PhaseDistribution []rankedEntry `json:"phase_distribution"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("normalized output is not valid JSON: %v", err)
	}
	for _, e := range out.PhaseDistribution {
		sum += e.Count
	}
	return out.PhaseDistribution, sum
}

// TestPhaseDistributionSumEqualsReturned reproduces the live bug: recruiting
// "heart disease" returned 10 trials but the CLI distribution summed to 5
// because 5 trials had no phases at all. After normalization the counts must
// sum to exactly the returned trial count, with the phaseless trials in an
// explicit "Not specified" bucket.
func TestPhaseDistributionSumEqualsReturned(t *testing.T) {
	trials := []string{
		trialWithPhases("NCT07476703", nil),
		trialWithPhases("NCT05719545", nil),
		trialWithPhases("NCT06434012", nil),
		trialWithPhases("NCT07154186", nil),
		trialWithPhases("NCT05180942", nil),
		trialWithPhases("NCT00000001", []string{"NA"}),
		trialWithPhases("NCT00000002", []string{"NA"}),
		trialWithPhases("NCT00000003", []string{"NA"}),
		trialWithPhases("NCT00000004", []string{"NA"}),
		trialWithPhases("NCT00000005", []string{"PHASE4"}),
	}
	raw := []byte(`{"query":"heart disease","total_matching":4004,"returned":10,` +
		`"phase_distribution":[{"label":"N/A","count":4},{"label":"Phase 4","count":1}],` +
		`"trials":[` + strings.Join(trials, ",") + `]}`)
	if !json.Valid(raw) {
		t.Fatal("fixture invalid")
	}
	entries, sum := phaseDist(t, normalizePhaseDistribution(raw))
	if sum != 10 {
		t.Errorf("phase_distribution sums to %d, want 10 (== returned)", sum)
	}
	want := map[string]int{"Not specified": 5, "N/A": 4, "Phase 4": 1}
	for _, e := range entries {
		if want[e.Label] != e.Count {
			t.Errorf("label %q count = %d, want %d", e.Label, e.Count, want[e.Label])
		}
		delete(want, e.Label)
	}
	for l := range want {
		t.Errorf("label %q missing from normalized distribution", l)
	}
}

func TestPhaseDistributionMultiPhaseCountsOnce(t *testing.T) {
	raw := []byte(`{"returned":2,"phase_distribution":[{"label":"Phase 1","count":1},{"label":"Phase 2","count":1},{"label":"Phase 3","count":1}],` +
		`"trials":[` + trialWithPhases("NCT00000001", []string{"PHASE1", "PHASE2"}) + `,` +
		trialWithPhases("NCT00000002", []string{"PHASE3"}) + `]}`)
	entries, sum := phaseDist(t, normalizePhaseDistribution(raw))
	if sum != 2 {
		t.Errorf("sum = %d, want 2 (multi-phase trial must count once)", sum)
	}
	found := false
	for _, e := range entries {
		if e.Label == "Phase 1/Phase 2" && e.Count == 1 {
			found = true
		}
	}
	if !found {
		t.Errorf("want joined label \"Phase 1/Phase 2\", got %+v", entries)
	}
}

func TestPhaseDistributionNestedCompare(t *testing.T) {
	side := `{"name":"aspirin","phase_distribution":[{"label":"N/A","count":1}],` +
		`"trials":[` + trialWithPhases("NCT00000001", nil) + `,` + trialWithPhases("NCT00000002", []string{"PHASE2"}) + `]}`
	raw := []byte(`{"drug_a":` + side + `,"drug_b":` + side + `}`)
	var out struct {
		DrugA json.RawMessage `json:"drug_a"`
	}
	if err := json.Unmarshal(normalizePhaseDistribution(raw), &out); err != nil {
		t.Fatal(err)
	}
	_, sum := phaseDist(t, out.DrugA)
	if sum != 2 {
		t.Errorf("nested drug_a distribution sums to %d, want 2", sum)
	}
}

func TestPhaseDistributionPassthrough(t *testing.T) {
	for _, raw := range [][]byte{
		[]byte(`not json`),
		[]byte(`[1,2]`),
		[]byte(`{"returned":3,"trials":[{"id":"x"}]}`),                    // no phase_distribution
		[]byte(`{"phase_distribution":[{"label":"N/A","count":1}]}`),      // no trial list
		[]byte(`{"phase_distribution":"oops","trials":"also-oops"}`),      // wrong shapes
		[]byte(`{"score":0.4,"level":"medium","factors":[{"name":"x"}]}`), // risk shape
	} {
		if got := normalizePhaseDistribution(raw); !bytes.Equal(got, raw) {
			t.Errorf("input %q must pass through byte-identical, got %q", raw, got)
		}
	}
}

// ---- /config.json (browser auth bootstrap) -----------------------------------

// serveConfig runs handleRoot against /config.json with the two Supabase
// variables set to the given values.
func serveConfig(t *testing.T, url, key string) *httptest.ResponseRecorder {
	t.Helper()
	t.Setenv("SUPABASE_URL", url)
	t.Setenv("SUPABASE_PUBLISHABLE_KEY", key)
	rec := httptest.NewRecorder()
	handleRoot(rec, httptest.NewRequest(http.MethodGet, "/config.json", nil))
	return rec
}

func decodeConfig(t *testing.T, rec *httptest.ResponseRecorder) browserConfig {
	t.Helper()
	var cfg browserConfig
	if err := json.Unmarshal(rec.Body.Bytes(), &cfg); err != nil {
		t.Fatalf("/config.json body is not valid JSON (%v): %s", err, rec.Body.String())
	}
	return cfg
}

func TestConfigJSONServesTheConfiguredPair(t *testing.T) {
	rec := serveConfig(t, "https://proj.supabase.co", "sb_publishable_abc123")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	// A stale key surviving a key rotation would be hard to diagnose from the
	// browser side, so the response must never be cached.
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want %q", got, "no-store")
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}
	cfg := decodeConfig(t, rec)
	if cfg.SupabaseURL != "https://proj.supabase.co" || cfg.SupabaseAnonKey != "sb_publishable_abc123" {
		t.Errorf("config = %+v, want the configured pair", cfg)
	}
}

// A missing or blank variable is not an error: an empty PAIR with status 200 is
// the answer that puts the page into unauthenticated mode. Half a config would
// be worse than none — the page would build a client it cannot use.
func TestConfigJSONEmptyPairWhenUnset(t *testing.T) {
	for _, tc := range []struct{ name, url, key string }{
		{"both unset", "", ""},
		{"key unset", "https://proj.supabase.co", ""},
		{"url unset", "", "sb_publishable_abc123"},
		{"both blank", "   ", "\t"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := serveConfig(t, tc.url, tc.key)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200", rec.Code)
			}
			if cfg := decodeConfig(t, rec); cfg.SupabaseURL != "" || cfg.SupabaseAnonKey != "" {
				t.Errorf("config = %+v, want both fields empty", cfg)
			}
		})
	}
}

// handleRoot's "/" case falls through to "/healthz" when index.html cannot be
// read, and Go's fallthrough goes to whichever case is NEXT IN SOURCE ORDER —
// which is why /config.json sits above them both. This is the test that fails
// if a later edit moves it in between.
func TestRootFallbackSurvivesTheConfigCase(t *testing.T) {
	t.Chdir(t.TempDir()) // no index.html to read here
	rec := httptest.NewRecorder()
	handleRoot(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if got := rec.Body.String(); got != "ok" {
		t.Errorf("body = %q, want %q — the fallthrough landed on the wrong case", got, "ok")
	}
}

// pinnedDefaults is the reviewed default model per provider (2026-10-01;
// gemini re-measured 2026-11-23; anthropic and gemini moved 2026-12-23; see the verification status in the registry). The parity check below cannot see
// a registry edit on its own — the page reads whatever the registry says — so
// this table is what makes a default change a deliberate, reviewed edit.
var pinnedDefaults = map[string]string{
	"anthropic":  "claude-sonnet-5-6",
	"openai":     "gpt-6.2-sol",
	"gemini":     "gemini-helium",
	"groq":       "llama-3.3-70b-versatile",
	"mistral":    "mistral-small-latest",
	"deepseek":   "deepseek-flash",
	"zai":        "glm-5",
	"moonshot":   "kimi-k2.6",
	"qwen":       "qwen3-max",
	"minimax":    "MiniMax-M2.7",
	"xai":        "grok-4.3",
	"openrouter": "deepseek/deepseek-v4.1-flash",
}

// The default the page shows for a provider is the default the server applies
// when the model field is blank: one registry, served through /config.json.
// Decoded generically so the test reads the wire shape, not the Go struct.
func TestConfigJSONDefaultsMatchRegistry(t *testing.T) {
	rec := serveConfig(t, "", "")
	var cfg struct {
		Providers map[string]struct {
			DefaultModel string   `json:"default_model"`
			Models       []string `json:"models"`
		} `json:"providers"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &cfg); err != nil {
		t.Fatalf("/config.json body is not valid JSON (%v): %s", err, rec.Body.String())
	}
	if len(cfg.Providers) != len(providers) {
		t.Errorf("/config.json lists %d providers, registry has %d", len(cfg.Providers), len(providers))
	}
	for name, spec := range providers {
		got, ok := cfg.Providers[name]
		if !ok {
			t.Errorf("provider %s missing from /config.json", name)
			continue
		}
		if got.DefaultModel != spec.DefaultModel {
			t.Errorf("provider %s: page default %q, server default %q", name, got.DefaultModel, spec.DefaultModel)
		}
		// The default must be among its own suggestions, or the datalist hides it.
		found := false
		for _, m := range got.Models {
			found = found || m == got.DefaultModel
		}
		if !found {
			t.Errorf("provider %s: default %q is not in its model list %v", name, got.DefaultModel, got.Models)
		}
	}
	for name, want := range pinnedDefaults {
		if got := providers[name].DefaultModel; got != want {
			t.Errorf("provider %s: registry default %q, pinned %q", name, got, want)
		}
	}
	html, err := os.ReadFile("index.html")
	if err != nil {
		t.Fatal(err)
	}
	// An empty map filled from /config.json is fine; a literal with entries is
	// the second copy this test exists to prevent.
	if regexp.MustCompile(`DEFAULT_MODELS\s*=\s*\{\s*[^}\s]`).Match(html) {
		t.Error("index.html still hardcodes DEFAULT_MODELS; it must read the defaults from /config.json")
	}
}

func TestContentTokens(t *testing.T) {
	got := contentTokens("Type 2 Diabetes, with the insulin!")
	want := []string{"type", "diabetes", "insulin"}
	if len(got) != len(want) {
		t.Fatalf("tokens = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("token[%d] = %q, want %q", i, got[i], want[i])
		}
	}
	if toks := contentTokens("in of to a an or vs"); len(toks) != 0 {
		t.Errorf("stopword-only query must yield no tokens, got %v", toks)
	}
	// Accent folding: Hungarian/French letters compare in the base alphabet.
	if toks := contentTokens("sclérose"); len(toks) != 1 || toks[0] != "sclerose" {
		t.Errorf("accent fold failed: %v", toks)
	}
}

// ---- trial list keys always present ------------------------------------------

// The CLI tags conditions, interventions, countries and secondary_ids
// omitempty, so a live 126-row "diabetes" JSON export had 14 rows with no
// "countries" key and NCT02456051 with no "interventions" key. Every Trial row
// (recognised by its always-present "phases" key) must carry all four as [].
func TestNormalizeTrialPhaseFillsMissingListKeys(t *testing.T) {
	raw := []byte(`{"returned":2,"results":[` +
		`{"id":"NCT02456051","phase":"","phases":[],"conditions":["Diabetes"]},` +
		`{"id":"NCT00000002","phase":"PHASE2","phases":["PHASE2"],"conditions":["T2DM"],"interventions":["Metformin"],"countries":["India"],"secondary_ids":[{"id":"X"}]}]}`)
	var out struct {
		Results []map[string]json.RawMessage `json:"results"`
	}
	if err := json.Unmarshal(normalizeTrialPhase(raw), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Results) != 2 {
		t.Fatalf("want 2 rows, got %d", len(out.Results))
	}
	for _, k := range []string{"countries", "interventions", "secondary_ids"} {
		if got := string(out.Results[0][k]); got != "[]" {
			t.Errorf("row NCT02456051 %q = %q, want []", k, got)
		}
	}
	// Present values are never touched.
	if got := string(out.Results[0]["conditions"]); got != `["Diabetes"]` {
		t.Errorf("existing conditions rewritten: %s", got)
	}
	if got := string(out.Results[1]["countries"]); got != `["India"]` {
		t.Errorf("existing countries rewritten: %s", got)
	}
	// Dates and why_stopped stay absent: absent means "not posted".
	for _, k := range []string{"start_date", "primary_completion_date", "completion_date", "why_stopped"} {
		if _, ok := out.Results[0][k]; ok {
			t.Errorf("%q must stay absent", k)
		}
	}
}

// The relevance gate moves dropped trials to "filtered_out"; those rows follow
// the same fill rule as "results" so one response has one rule.
func TestNormalizeTrialPhaseFillsFilteredOut(t *testing.T) {
	full := `{"id":"NCT00000001","title":"a","phase":"PHASE2","phases":["PHASE2"],"conditions":["x"],"interventions":["y"],"countries":["India"],"secondary_ids":[]}`
	raw := []byte(`{"results":[` + full + `],"filtered_count":1,"filtered_out":[{"id":"NCT00000002","title":"t","phases":["PHASE2"],"conditions":["x"],"interventions":["y"]}]}`)
	got := normalizeTrialPhase(raw)
	var out struct {
		Results     []json.RawMessage            `json:"results"`
		FilteredOut []map[string]json.RawMessage `json:"filtered_out"`
	}
	if err := json.Unmarshal(got, &out); err != nil {
		t.Fatal(err)
	}
	if len(out.FilteredOut) != 1 {
		t.Fatalf("want 1 filtered_out row, got %d", len(out.FilteredOut))
	}
	for _, k := range []string{"countries", "secondary_ids"} {
		if v := string(out.FilteredOut[0][k]); v != "[]" {
			t.Errorf("filtered_out[0] %q = %q, want []", k, v)
		}
	}
	s := string(got)
	iID, iTitle, iCountries := strings.Index(s, `"id":"NCT00000002"`), strings.Index(s, `"title":"t"`), strings.Index(s, `"countries":[]`)
	if iID < 0 || iTitle < iID || iCountries < iTitle {
		t.Errorf("filtered_out key order changed: id=%d title=%d countries=%d in %s", iID, iTitle, iCountries, s)
	}
	if len(out.Results) != 1 || string(out.Results[0]) != full {
		t.Errorf("results[0] changed: %v", out.Results)
	}
}

func TestNormalizeTrialPhaseFilteredOutCompleteIsByteIdentical(t *testing.T) {
	row := `{"id":"NCT1","phase":"NA","phases":["NA"],"conditions":[],"interventions":[],"countries":[],"secondary_ids":[]}`
	raw := []byte(`{"results":[` + row + `],"filtered_count":1,"filtered_out":[` + row + `]}`)
	if got := normalizeTrialPhase(raw); !bytes.Equal(got, raw) {
		t.Errorf("complete lists must pass through byte-identical, got %s", got)
	}
}

func TestNormalizeTrialPhaseListKeysOnlyOnTrialRows(t *testing.T) {
	// A row without the Trial signature ("phases") gets no list keys.
	raw := []byte(`{"results":[{"name":"x","phase":"PHASE1"}]}`)
	if got := normalizeTrialPhase(raw); !bytes.Equal(got, raw) {
		t.Errorf("non-trial row must pass through byte-identical, got %s", got)
	}
}

// fillTrialListKeys made nearly every live row go through a map re-encode,
// which sorts keys alphabetically; the table takes its columns from row 0's
// key order, so it started with completion_date instead of id. A filled row
// keeps the CLI's key order, with the added keys only at the end.
func TestNormalizeTrialPhaseKeepsKeyOrder(t *testing.T) {
	row := `{"id":"NCT03427931","title":"CGM Use","status":"COMPLETED","phase":"NA","phases":["NA"],"conditions":["T1DM"],"interventions":["CGM"],"sponsor":"UVA","countries":["United States"],"completion_date":"2019-07-11","enrollment":7,"has_results":true,"source":"clinicaltrials.gov"}`
	raw := []byte(`{"results":[` + row + `]}`)
	var out struct {
		Results []json.RawMessage `json:"results"`
	}
	if err := json.Unmarshal(normalizeTrialPhase(raw), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Results) != 1 {
		t.Fatalf("want 1 row, got %d", len(out.Results))
	}
	want := strings.TrimSuffix(row, "}") + `,"secondary_ids":[]}`
	if got := string(out.Results[0]); got != want {
		t.Errorf("row key order changed:\n got %s\nwant %s", got, want)
	}
}

// Pretty-printed rows and an empty {} row get the missing keys spliced in
// as valid JSON; a Trial row that needs nothing passes through untouched.
func TestNormalizeTrialPhaseSpliceShapes(t *testing.T) {
	pretty := "{\n  \"id\": \"NCT1\",\n  \"phases\": [],\n  \"conditions\": [\"D\"]\n}"
	raw := []byte("{\"results\":[" + pretty + ",\n {} ]}")
	got := normalizeTrialPhase(raw)
	if !json.Valid(got) {
		t.Fatalf("output is not valid JSON: %s", got)
	}
	var out struct {
		Results []map[string]any `json:"results"`
	}
	if err := json.Unmarshal(got, &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Results) != 2 {
		t.Fatalf("want 2 rows, got %d", len(out.Results))
	}
	p := out.Results[0]
	if p["id"] != "NCT1" || p["phase"] != "" {
		t.Errorf("pretty row id/phase = %v/%v", p["id"], p["phase"])
	}
	if c, _ := p["conditions"].([]any); len(c) != 1 || c[0] != "D" {
		t.Errorf("pretty row conditions = %v, want [D]", p["conditions"])
	}
	for _, k := range []string{"interventions", "countries", "secondary_ids"} {
		if v, ok := p[k].([]any); !ok || len(v) != 0 {
			t.Errorf("pretty row %q = %v, want []", k, p[k])
		}
	}
	// {} is no Trial row (no "phases"): it gets "phase" only, without a
	// leading comma.
	if e := out.Results[1]; len(e) != 1 || e["phase"] != "" {
		t.Errorf("empty row = %v, want {phase:\"\"}", e)
	}

	full := []byte(`{"results":[{"id":"NCT2","phase":"PHASE2","phases":["PHASE2"],"conditions":[],"interventions":[],"countries":[],"secondary_ids":[]}]}`)
	if got := normalizeTrialPhase(full); !bytes.Equal(got, full) {
		t.Errorf("row needing nothing must stay byte-identical, got %s", got)
	}
}

// sync and import mutate server-side state and sit behind forward_auth
// kind=base (no role check), so they must not be routable (OWASP API5).
func TestDataManagementRejectsSyncAndImport(t *testing.T) {
	post := func(body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		handleGroup(rec, httptest.NewRequest(http.MethodPost, "/api/data-management", strings.NewReader(body)), "data-management")
		return rec
	}
	for _, body := range []string{`{"command":"sync"}`, `{"command":"import","resource":"studies"}`} {
		rec := post(body)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "unknown command") {
			t.Errorf("%s: got %d %s, want 400 unknown command", body, rec.Code, rec.Body.String())
		}
	}
	rec := post(`{"command":"export","resource":"studies"}`)
	if rec.Code == http.StatusBadRequest && strings.Contains(rec.Body.String(), "unknown command") {
		t.Errorf("export must stay allowed, got %d %s", rec.Code, rec.Body.String())
	}
	got := sortedKeys(groups["data-management"])
	if strings.Join(got, ",") != "export,export-fhir" {
		t.Errorf("data-management commands = %v, want [export export-fhir]", got)
	}
}

// Every group must be an explicit LLM decision: allowed or explicitly denied.
// A forgotten group would fail closed anyway, but this makes the choice visible.
func TestLLMGroupPolicyIsComplete(t *testing.T) {
	if len(groups) < 6 {
		t.Fatalf("command table has %d groups, want at least 6", len(groups))
	}
	for g := range groups {
		in, out := llmGroups[g], noLLMGroups[g]
		switch {
		case in && out:
			t.Errorf("group %q is in both llmGroups and noLLMGroups", g)
		case !in && !out:
			t.Errorf("group %q is in neither llmGroups nor noLLMGroups", g)
		}
	}
	for name, m := range map[string]map[string]bool{"llmGroups": llmGroups, "noLLMGroups": noLLMGroups} {
		for g := range m {
			if _, ok := groups[g]; !ok {
				t.Errorf("%s holds %q, which is not in the command table", name, g)
			}
		}
	}
}

func TestSkipLLM(t *testing.T) {
	if n := len(groups["system"]); n < 8 {
		t.Fatalf("system group has %d commands, want at least 8", n)
	}
	for _, g := range []string{"system", "data-management"} {
		for cmd := range groups[g] {
			if !skipLLM(g, cmd) {
				t.Errorf("skipLLM(%q, %q) = false, want true", g, cmd)
			}
		}
	}
	tests := []struct {
		group, cmd string
		want       bool
	}{
		{"recruiting-watch", "tail", true},
		{"search-discovery", "tail", true},
		{"no-such-group", "search", true},
		{"search-discovery", "search", false},
		{"recruiting-watch", "recruiting", false},
		{"trial-analysis", "risk", false},
		{"comparison", "compare", false},
	}
	for _, tc := range tests {
		if got := skipLLM(tc.group, tc.cmd); got != tc.want {
			t.Errorf("skipLLM(%q, %q) = %v, want %v", tc.group, tc.cmd, got, tc.want)
		}
	}
}
