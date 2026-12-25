// providers.go — the in-process BYOK LLM layer.
//
// The vendored clinical-trials CLI is purely heuristic/keyless: it never reads
// a provider key and never calls an LLM. All LLM work therefore happens HERE,
// in the web layer, as a post-processing step: the CLI's JSON output plus the
// user's free-text input (query / condition / drug / NCT ID) are sent in ONE
// chat-completions call to the caller-selected provider, which returns a
// plain-language synthesis (summary, key points, caveats, and an explicit
// not-medical-advice line). The CLI result is always returned verbatim; an LLM
// failure degrades to the keyless result plus a redacted llm_error.
//
// SECURITY MODEL (same rules as main.go, do not weaken):
//   - The key lives in memory for one request and goes into exactly one
//     outbound Authorization/x-api-key header over HTTPS. Never logged,
//     never persisted, never placed in any environment.
//   - Every error string that could contain a provider response body passes
//     through redact() (exact-key removal) plus control-byte stripping and
//     truncation before it reaches a client or a log line.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"
)

// llmTimeout bounds the single synthesis call; it must fit inside the 120s
// request budget in runCLI with room for the CLI run that precedes it.
const llmTimeout = 60 * time.Second

// llmRetryWait is the pause before the single retry of a 502/503/504 or a
// transport error. The retry runs inside the same llmTimeout context. A var so
// tests can shorten it.
var llmRetryWait = time.Second

// authStyle selects how the key is presented and which wire format is used.
type authStyle int

const (
	styleOpenAI    authStyle = iota // POST {base}/chat/completions, Authorization: Bearer
	styleAnthropic                  // POST {base}/messages, x-api-key + anthropic-version
)

// verification records how a provider's model IDs were last checked.
type verification string

const (
	verifiedLive         verification = "live"            // 3/3 live minimal requests succeeded
	verifiedDocs         verification = "docs-verified"   // ID read from the provider's official docs
	verifiedNotRechecked verification = "not re-verified" // carried over unchecked
)

// providerSpec describes one BYOK provider. BaseURL is the API root WITHOUT
// the /chat/completions (or /messages) suffix; DefaultModel is used when the
// caller sends no model override.
type providerSpec struct {
	BaseURL      string
	DefaultModel string
	// Models are the suggestions the page offers, most recommended first.
	// The field stays free text, so this is a hint list, not an allow-list.
	Models []string
	Style  authStyle
	// JSONFormat requests JSON-object output via the OpenAI-wire
	// response_format parameter. Only meaningful for styleOpenAI providers;
	// enabled only where the endpoint is known to accept it (openrouter).
	JSONFormat bool
	Verified   verification
}

// providers is the full BYOK registry and the ONLY place model IDs live: the
// page reads defaults and suggestions from /config.json (see browserConfig).
// Everything except anthropic speaks the OpenAI chat-completions format; gemini
// via Google's OpenAI-compatibility endpoint, qwen via DashScope's international
// compatible-mode endpoint. openrouter is a meta-provider: its model string
// selects any hosted model (including :free ones), so the UI treats model as
// effectively required there.
//
// Status as of 2026-10-01. live: openai, anthropic, gemini, deepseek (every
// listed ID answered 3/3 minimal requests; gemini-3.1-pro-preview got 429 3/3
// and is deliberately absent). docs-verified: xai (grok-4.3 is the redirect
// target in docs.x.ai's May 15 migration guide) and openrouter (current
// DeepSeek ID in OpenRouter's /api/v1/models list). The other six carry their
// origin/main IDs unchecked. anthropic's default moved from Haiku 4.5 to
// Haiku 5.5 (4.5 stays listed for BYOK users). Claude 5.5 models have thinking
// on by default and it counts against anthropicMaxTokens, so the Haiku 5.5
// request sends thinking disabled (other models unchanged). The 5.5 default is
// not yet verified live from this repo.
//
// Re-measured 2026-11-23 with minimal JSON requests. openai: gpt-6-luna,
// gpt-6.2-sol, gpt-6.1-terra and gpt-6.2-astra answered 3/3 each (gpt-6.1-luna
// and gpt-6.2-luna do not exist, HTTP 404). gemini: 3.5-flash-lite 6/8,
// 3.8-flash 2/8, 3.6-flash 1/3, gemini-4-hydrogen 0/15; every miss was HTTP
// 503 "high demand", so the IDs exist but answer unevenly. flash-lite is the
// gemini default and the gemini list is ordered by that count.
// 2026-11-24 (Laci's decision, measured in Corpova on IMT/COPD study stances):
// defaults are gpt-6.2-sol, claude-sonnet-5-5 and gemini-4-hydrogen, each
// listed first; claude-haiku-4-5 stays listed for BYOK users. Re-measured
// 2026-11-24 (10 minimal requests, reasoning_effort "low"): gemini-4-hydrogen
// answered 10/10 with no 503.
//
// 2026-12-25 (Laci's decision): claude-sonnet-5-6 is the anthropic default and
// claude-opus-5-6 replaces 5.5 (minimal requests: 3/3 and 1/1 answered).
// gemini-4-hydrogen stays the gemini default and gemini-helium is offered:
// interleaved, hydrogen answered 2/5, 3.8-flash 0/5 and helium 0/5 (1/5 earlier
// that morning); the misses were HTTP 503 or no response.
var providers = map[string]providerSpec{
	"anthropic": {BaseURL: "https://api.anthropic.com/v1", DefaultModel: "claude-sonnet-5-6",
		Models: []string{"claude-sonnet-5-6", "claude-haiku-5-5", "claude-opus-5-6", "claude-haiku-4-5"}, Style: styleAnthropic, Verified: verifiedLive},
	"openai": {BaseURL: "https://api.openai.com/v1", DefaultModel: "gpt-6.2-sol",
		Models: []string{"gpt-6.2-sol", "gpt-6-luna", "gpt-6.2-astra", "gpt-6.1-terra"}, Style: styleOpenAI, Verified: verifiedLive},
	"gemini": {BaseURL: "https://generativelanguage.googleapis.com/v1beta/openai", DefaultModel: "gemini-4-hydrogen",
		Models: []string{"gemini-4-hydrogen", "gemini-3.5-flash-lite", "gemini-helium", "gemini-3.8-flash", "gemini-3.6-flash"}, Style: styleOpenAI, Verified: verifiedLive},
	"groq": {BaseURL: "https://api.groq.com/openai/v1", DefaultModel: "llama-3.3-70b-versatile",
		Models: []string{"llama-3.3-70b-versatile"}, Style: styleOpenAI, Verified: verifiedNotRechecked},
	"mistral": {BaseURL: "https://api.mistral.ai/v1", DefaultModel: "mistral-small-latest",
		Models: []string{"mistral-small-latest"}, Style: styleOpenAI, Verified: verifiedNotRechecked},
	"deepseek": {BaseURL: "https://api.deepseek.com", DefaultModel: "deepseek-flash",
		Models: []string{"deepseek-flash", "deepseek-v4-pro"}, Style: styleOpenAI, Verified: verifiedLive},
	"zai": {BaseURL: "https://api.z.ai/api/paas/v4", DefaultModel: "glm-5",
		Models: []string{"glm-5"}, Style: styleOpenAI, Verified: verifiedNotRechecked},
	"moonshot": {BaseURL: "https://api.moonshot.ai/v1", DefaultModel: "kimi-k2.6",
		Models: []string{"kimi-k2.6"}, Style: styleOpenAI, Verified: verifiedNotRechecked},
	"qwen": {BaseURL: "https://dashscope-intl.aliyuncs.com/compatible-mode/v1", DefaultModel: "qwen3-max",
		Models: []string{"qwen3-max"}, Style: styleOpenAI, Verified: verifiedNotRechecked},
	"minimax": {BaseURL: "https://api.minimax.io/v1", DefaultModel: "MiniMax-M2.7",
		Models: []string{"MiniMax-M2.7"}, Style: styleOpenAI, Verified: verifiedNotRechecked},
	"xai": {BaseURL: "https://api.x.ai/v1", DefaultModel: "grok-4.3",
		Models: []string{"grok-4.3"}, Style: styleOpenAI, Verified: verifiedDocs},
	// openrouter/free stays suggested: the page's OpenRouter hint names it.
	"openrouter": {BaseURL: "https://openrouter.ai/api/v1", DefaultModel: "deepseek/deepseek-v4.1-flash",
		Models: []string{"deepseek/deepseek-v4.1-flash", "openrouter/free"}, Style: styleOpenAI, JSONFormat: true, Verified: verifiedDocs},
}

// supportedProviders is the sorted name list used in error messages.
var supportedProviders = func() string {
	names := make([]string, 0, len(providers))
	for n := range providers {
		names = append(names, n)
	}
	sort.Strings(names)
	return strings.Join(names, ", ")
}()

// llmSynthesis is the structured post-processing summary returned to clients
// under "llm_synthesis". The schema is generic across every command shape
// (risk, safety, compare, search, forecast, …): a plain-language summary,
// key points citing concrete numbers/IDs from the tool output, caveats, and
// an explicit not-medical-advice line.
type llmSynthesis struct {
	Summary   string   `json:"summary"`
	KeyPoints []string `json:"key_points"`
	Caveats   []string `json:"caveats"`
	NotAdvice string   `json:"not_advice"`
	Model     string   `json:"model"`
	// GroundingNote is set by groundSynthesis when post-validation removed or
	// flagged statements that referenced data absent from the tool output. It
	// is rendered as a visible warning in the UI.
	GroundingNote string `json:"grounding_note,omitempty"`
	// TrialRelevance is the model's per-trial on-topic judgement for search
	// results (Corpova's study_stances pattern). The keyword gate in main.go
	// matches ANY query word, so "intermittent fasting" keeps cilostazol
	// trials for "Intermittent Claudication"; a stricter word rule was measured
	// on live exports and dropped real Post-COVID and ELE-101 depression
	// trials. So the model labels, nothing is hidden, and the reader sees why.
	TrialRelevance []trialRelevance `json:"trial_relevance,omitempty"`
	// GeneratedAt is when the server received the model's answer (RFC 3339,
	// UTC), so screen and exports state exactly when the analysis was made.
	GeneratedAt string `json:"generated_at,omitempty"`
	// ReviewedTo is the index (in the returned results array) one past the last
	// trial the model was shown: the first pass shows rows [0, 60), a review
	// pass with review_offset N shows [N, N+60). The page uses it to offer
	// "Review next" while rows remain beyond it. Set for search only.
	ReviewedTo int `json:"reviewed_to,omitempty"`
}

// trialRelevance is one entry of llmSynthesis.TrialRelevance.
type trialRelevance struct {
	ID        string `json:"id"`
	Relevance string `json:"relevance"`
	Reason    string `json:"reason"`
}

// maxTrialRelevance matches maxEntriesForLLM: the model only sees that many
// trials, so it cannot judge more.
const maxTrialRelevance = maxEntriesForLLM

// maxRelevanceReason caps one reason; the prompt asks for one short sentence.
const maxRelevanceReason = 200

var validRelevance = map[string]bool{"on_topic": true, "partial": true, "off_topic": true}

// cleanTrialRelevance keeps entries whose id is an NCT ID present in the tool
// output (an invented ID would label nothing real), whose relevance is one of
// the three labels, and drops duplicates; the reason is trimmed and capped.
func cleanTrialRelevance(in []trialRelevance, source []byte) []trialRelevance {
	src := string(source)
	seen := map[string]bool{}
	out := make([]trialRelevance, 0, len(in))
	for _, t := range in {
		id := strings.ToUpper(strings.TrimSpace(t.ID))
		rel := strings.ToLower(strings.TrimSpace(t.Relevance))
		if !groundNCTRe.MatchString(id) || len(id) != 11 || !strings.Contains(src, id) {
			continue
		}
		if !validRelevance[rel] || seen[id] {
			continue
		}
		seen[id] = true
		reason := strings.TrimSpace(t.Reason)
		if r := []rune(reason); len(r) > maxRelevanceReason {
			reason = string(r[:maxRelevanceReason])
		}
		out = append(out, trialRelevance{ID: id, Relevance: rel, Reason: reason})
		if len(out) >= maxTrialRelevance {
			break
		}
	}
	return out
}

// defaultNotAdvice is enforced when the model omits or blanks the field: the
// disclaimer must always reach the client.
const defaultNotAdvice = "Informational only — not medical advice."

// maxCLIJSONForPrompt caps how much CLI output is embedded in the prompt so
// large result lists cannot blow the model's context window. Same cap as the
// scientific-consensus template; well inside typical context limits.
const maxCLIJSONForPrompt = 56 * 1024

// maxEntriesForLLM caps how many entries of each large array (results, trials,
// sources) the LLM sees. clinical-trials entries are compact (no abstracts),
// so 60 entries per array stay comfortably inside maxCLIJSONForPrompt. Without
// the trim, the naive byte cap could cut a large trailing array mid-JSON,
// silently corrupting exactly the data the LLM needs.
// Raised 25 -> 60 on 2026-11-24 so the per-trial relevance labels cover more
// of a Limit-200 search: measured on the live exports, 60 whitelisted trial
// rows are 29-31 KB (25 were 12-13 KB), still well under maxCLIJSONForPrompt.
const maxEntriesForLLM = 60

// largeArrayKeys are the clinical-trials CLI output keys that can carry big
// lists worth trimming. (factors lists are short risk explanations and are
// kept whole.)
var largeArrayKeys = []string{"results", "trials", "sources"}

// trialFieldKeys are the array keys whose entries are trial rows and therefore
// get the noise-reduction field whitelist below (sources entries are already
// tiny and stay whole).
var trialFieldKeys = map[string]bool{"results": true, "trials": true}

// llmTrialFields is the whitelist of trial-row fields the LLM sees. Everything
// else (sponsor_class, last_update, source, secondary_ids, relevance scores …)
// is registry bookkeeping: noise that invites hallucination without adding
// summarizable signal. Only the LLM's copy is filtered — the client always
// receives the full row.
var llmTrialFields = map[string]bool{
	"id": true, "nct_id": true, "title": true, "status": true,
	"phase": true, "phases": true, "conditions": true, "interventions": true,
	"countries": true, "sponsor": true, "enrollment": true,
	"start_date": true, "completion_date": true, "primary_completion_date": true,
	"has_results": true, "why_stopped": true, "url": true,
}

// compactForLLM shrinks the CLI JSON before it is embedded in the prompt.
// Wherever the top-level object (or the drug_a/drug_b sub-objects of compare
// output) carries a results/trials/sources array longer than maxEntriesForLLM,
// the array is trimmed to its first entries (the CLI orders by relevance).
// Anything that fails to parse — or has nothing to trim — is returned
// unchanged. Only the LLM's copy is compacted; the client always receives the
// CLI JSON verbatim.
func compactForLLM(raw []byte) []byte {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return raw
	}
	if !compactObject(obj) {
		return raw
	}
	out, err := json.Marshal(obj)
	if err != nil {
		return raw
	}
	return out
}

// compactObject applies the large-array trim plus the trial-field whitelist to
// one object and recurses into compare's drug_a/drug_b sub-objects. Returns
// true when anything changed. Entries that already contain only whitelisted
// fields are kept byte-identical (no re-marshal), so outputs with nothing to
// strip still pass through unchanged.
func compactObject(obj map[string]json.RawMessage) bool {
	changed := false
	for _, k := range largeArrayKeys {
		rawList, ok := obj[k]
		if !ok {
			continue
		}
		var list []json.RawMessage
		if err := json.Unmarshal(rawList, &list); err != nil {
			continue
		}
		listChanged := false
		if len(list) > maxEntriesForLLM {
			list = list[:maxEntriesForLLM]
			listChanged = true
		}
		if trialFieldKeys[k] {
			for i, entry := range list {
				if slim, ok := stripTrialEntry(entry); ok {
					list[i] = slim
					listChanged = true
				}
			}
		}
		if listChanged {
			if enc, err := json.Marshal(list); err == nil {
				obj[k] = enc
				changed = true
			}
		}
	}
	for _, k := range []string{"drug_a", "drug_b"} {
		sub, ok := obj[k]
		if !ok {
			continue
		}
		var subObj map[string]json.RawMessage
		if err := json.Unmarshal(sub, &subObj); err != nil {
			continue
		}
		if compactObject(subObj) {
			if enc, err := json.Marshal(subObj); err == nil {
				obj[k] = enc
				changed = true
			}
		}
	}
	return changed
}

// stripTrialEntry removes non-whitelisted fields from one trial row. Returns
// the slimmed entry and true only when something was actually removed; a row
// that is already clean is left byte-identical.
func stripTrialEntry(entry json.RawMessage) (json.RawMessage, bool) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(entry, &m); err != nil {
		return entry, false
	}
	dropped := false
	for k := range m {
		if !llmTrialFields[k] {
			delete(m, k)
			dropped = true
		}
	}
	if !dropped {
		return entry, false
	}
	enc, err := json.Marshal(m)
	if err != nil {
		return entry, false
	}
	return enc, true
}

// relevanceRule is the instruction for the per-trial labels, shared by the
// full synthesis prompt (rule 9) and the label-only review prompt so the two
// passes can never judge by different words.
const relevanceRule = "In trial_relevance, judge EVERY trial in the tool output against the user's input: on_topic (the trial studies it), partial (related but a different population, condition or intervention), off_topic (matched only a shared word, e.g. a drug study \"under fasting conditions\" for an \"intermittent fasting\" search). Give one short reason per trial, based only on its title, conditions and interventions."

// reviewPrompt builds the label-only prompt of a review pass ("Review next 60"):
// the same compacted trial rows as the full prompt, only the labels asked for,
// so the answer is short and fits the llmTimeout like the first pass.
func reviewPrompt(inputs []string, cliJSON []byte, anchors string) string {
	cliJSON = compactForLLM(cliJSON)
	truncated := false
	if len(cliJSON) > maxCLIJSONForPrompt {
		cliJSON = cliJSON[:maxCLIJSONForPrompt]
		truncated = true
	}
	var b strings.Builder
	b.WriteString("You are a clinical-trials data analyst. Below is the JSON output of a clinical-trials search tool for the user's input(s):\n")
	for i, in := range inputs {
		fmt.Fprintf(&b, "INPUT %d: %s\n", i+1, in)
	}
	b.WriteString("\nTOOL OUTPUT (may be truncated):\n")
	b.Write(cliJSON)
	if truncated {
		b.WriteString("\n[NOTE: tool output was truncated mid-JSON; some entries may not be shown.]")
	}
	if anchors != "" {
		b.WriteString("\n\nEARLIER LABELS FROM THIS SAME SEARCH (an earlier pass already labelled these trials; they are not in the tool output above and must not be labelled again):\n")
		b.WriteString(anchors)
	}
	b.WriteString("\n\nSTRICT GROUNDING RULES:\n" +
		"1. Use ONLY facts present in the tool output above.\n" +
		"2. Use each trial's NCT ID exactly as it appears in the tool output; never invent an ID.\n" +
		"3. " + relevanceRule + "\n")
	if anchors != "" {
		b.WriteString("4. " + anchorRule + "\n")
	}
	b.WriteString("Your response is post-validated by software: labels for NCT IDs absent from the tool output are removed.\n\n" +
		"Respond with ONLY a JSON object, no markdown fences, with exactly this field:\n" +
		`{"trial_relevance":[{"id":"NCT ID","relevance":"on_topic|partial|off_topic","reason":"one short sentence"}]}`)
	return b.String()
}

// anchorRule asks a review pass to keep the standard of the earlier labels.
const anchorRule = "Apply the same standard as the EARLIER LABELS: a trial like an earlier one (same kind of population, condition and intervention) gets the same label, unless its title, conditions or interventions differ in a way that matters for the user's input."

// reviewAnchor is one label the page already holds for a trial before the
// review offset. Only the id and the label come from the client.
type reviewAnchor struct {
	ID        string `json:"id"`
	Relevance string `json:"relevance"`
}

const (
	// maxReviewAnchors caps how many earlier labels one review pass carries.
	maxReviewAnchors = 60
	// maxAnchorField caps the title, conditions and interventions text of one
	// anchor line; maxAnchorBytes caps the whole block (prompt size and time).
	maxAnchorField = 140
	maxAnchorBytes = 16 * 1024
)

// reviewAnchorLines turns the client's anchors into prompt lines. An anchor is
// used only when its label is one of the three, its id is a trial in the
// server's OWN results before offset (so a client cannot inject text or label
// a trial it never saw), and it is not a duplicate. The trial text comes from
// the CLI output, never from the client. Returns the lines and their count.
func reviewAnchorLines(raw []byte, offset int, anchors []reviewAnchor) (string, int) {
	if offset <= 0 || len(anchors) == 0 {
		return "", 0
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return "", 0
	}
	var list []map[string]json.RawMessage
	if err := json.Unmarshal(obj[trialListKey(obj)], &list); err != nil {
		return "", 0
	}
	if offset > len(list) {
		offset = len(list)
	}
	byID := map[string]map[string]json.RawMessage{}
	for _, e := range list[:offset] {
		id := anchorText(e["id"])
		if id == "" {
			id = anchorText(e["nct_id"])
		}
		if _, dup := byID[id]; id != "" && !dup {
			byID[id] = e
		}
	}
	var b strings.Builder
	seen := map[string]bool{}
	n := 0
	for i, a := range anchors {
		if n >= maxReviewAnchors || i >= 4*maxReviewAnchors {
			break
		}
		e, ok := byID[a.ID]
		if !ok || !validRelevance[a.Relevance] || seen[a.ID] {
			continue
		}
		line := fmt.Sprintf("- %s: %s | %s | conditions: %s | interventions: %s\n", a.ID, a.Relevance,
			clipAnchor(anchorText(e["title"])), clipAnchor(anchorText(e["conditions"])), clipAnchor(anchorText(e["interventions"])))
		if b.Len()+len(line) > maxAnchorBytes {
			break
		}
		seen[a.ID] = true
		b.WriteString(line)
		n++
	}
	return b.String(), n
}

// anchorText reads a JSON string or a list of strings ("a; b"); anything else
// gives "".
func anchorText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var list []string
	if json.Unmarshal(raw, &list) == nil {
		return strings.Join(list, "; ")
	}
	return ""
}

// clipAnchor puts one field on one line and caps it at maxAnchorField runes.
func clipAnchor(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > maxAnchorField {
		return string(r[:maxAnchorField]) + "…"
	}
	return s
}

// trialListKey names the trial array of a tool JSON: search returns
// "results", recruiting returns "trials" (cli-src/internal/cli/recruiting.go).
func trialListKey(obj map[string]json.RawMessage) string {
	if _, has := obj["results"]; !has {
		if _, has := obj["trials"]; has {
			return "trials"
		}
	}
	return "results"
}

// sliceResults returns the tool JSON with its trial array ("results", or
// "trials" for recruiting) cut to [offset, offset+maxEntriesForLLM) plus the
// full length of that array. ok is false when there is no trial array or
// offset is not inside it.
func sliceResults(raw []byte, offset int) (out []byte, total int, ok bool) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, 0, false
	}
	key := trialListKey(obj)
	rawList, has := obj[key]
	if !has {
		return nil, 0, false
	}
	var list []json.RawMessage
	if err := json.Unmarshal(rawList, &list); err != nil {
		return nil, 0, false
	}
	if offset < 0 || offset >= len(list) {
		return nil, len(list), false
	}
	end := offset + maxEntriesForLLM
	if end > len(list) {
		end = len(list)
	}
	enc, err := json.Marshal(list[offset:end])
	if err != nil {
		return nil, len(list), false
	}
	obj[key] = enc
	enc, err = json.Marshal(obj)
	if err != nil {
		return nil, len(list), false
	}
	return enc, len(list), true
}

// resultsLen is the length of the trial array ("results", or "trials" for
// recruiting) of the tool JSON (0 when the shape does not apply).
func resultsLen(raw []byte) int {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return 0
	}
	var list []json.RawMessage
	if err := json.Unmarshal(obj[trialListKey(obj)], &list); err != nil {
		return 0
	}
	return len(list)
}

// synthesisPrompt builds the single user message sent to the LLM. It is
// generic across every clinical-trials command shape and hard-codes the
// informational-only framing: the model must never tell a user what treatment
// to take. The fact sheet is derived from the FULL result before compaction
// (its numbers must be authoritative), then the CLI JSON is compacted
// (compactForLLM) and byte-capped with an explicit truncation note so a
// mid-JSON cut is never silent.
func synthesisPrompt(command string, inputs []string, cliJSON []byte) string {
	facts := buildFactSheet(cliJSON)
	cliJSON = compactForLLM(cliJSON)
	truncated := false
	if len(cliJSON) > maxCLIJSONForPrompt {
		cliJSON = cliJSON[:maxCLIJSONForPrompt]
		truncated = true
	}
	var b strings.Builder
	b.WriteString("You are a clinical-trials data analyst. Below is the JSON output of a clinical-trials intelligence tool (command: " + command + ") for the user's input(s):\n")
	for i, in := range inputs {
		fmt.Fprintf(&b, "INPUT %d: %s\n", i+1, in)
	}
	if facts != "" {
		b.WriteString("\n" + facts + "\n")
	}
	b.WriteString("\nTOOL OUTPUT (may be truncated):\n")
	b.Write(cliJSON)
	if truncated {
		b.WriteString("\n[NOTE: tool output was truncated mid-JSON; some entries may not be shown.]")
	}
	b.WriteString("\n\nWrite a plain-language synthesis of this tool output for a general reader.\n" +
		"IMPORTANT — this synthesis is INFORMATIONAL ONLY and is NOT medical or clinical advice. Never tell the user what treatment to take, never recommend starting, stopping, or switching any medication, and never advise enrolling in (or avoiding) any specific trial. Describe what the data shows; do not prescribe.\n" +
		"STRICT GROUNDING RULES — every one is mandatory:\n" +
		"1. Use ONLY facts present in the tool output above. For this task, nothing outside it exists.\n" +
		"2. Back every trial-level claim with its NCT ID in the same sentence, exactly as it appears in the tool output.\n" +
		"3. NEVER mention a country, sponsor, enrollment figure, or trial that does not appear verbatim in the tool output. Copy names and numbers character-for-character; do not paraphrase identifiers.\n" +
		"4. Do not rank or generalize (\"X leads\", \"most trials are…\") unless the counts in the tool output directly show it.\n" +
		"5. If the output is empty or too thin to summarize, say exactly that in the summary and caveats — never fill gaps with plausible-sounding facts.\n" +
		"6. Fields such as detail, level, score, and resolved — and any name/detail pair inside a factors array — are THIS TOOL'S OWN assessment, not facts reported by the trial or its registry. Attribute them to the tool and state what it assigned; never restate them as facts about the trial's participants, design, or results: a detail reading \"healthy enrollment target\" says the enrollment TARGET is realistic and says NOTHING about participants being healthy. Where the trial's own title or conditions contradict such a field, the trial's own words win.\n")
	if facts != "" {
		b.WriteString("7. Any number you state must come from PRE-COMPUTED FACTS above. Do not count items yourself. If a number is not listed there, do not mention that quantity at all — describe it qualitatively instead.\n")
	}
	b.WriteString("8. For a trial whose status is WITHDRAWN, TERMINATED or SUSPENDED and that carries a why_stopped field, give that stated reason with its NCT ID; never guess a reason for a trial without why_stopped.\n")
	search := relevanceCmds[command]
	if search {
		b.WriteString("9. " + relevanceRule + "\n")
	}
	b.WriteString("Your response is post-validated by software: statements referencing NCT IDs, countries, or numbers absent from the tool output are removed.\n\n" +
		"Respond with ONLY a JSON object, no markdown fences, with exactly these fields:\n")
	if search {
		b.WriteString(`{"summary":"2-4 plain-language sentences","key_points":["3-5 points citing concrete numbers/IDs from the tool output"],"caveats":["limitations, e.g. early phase, small N, registry-only signal"],"trial_relevance":[{"id":"NCT ID","relevance":"on_topic|partial|off_topic","reason":"one short sentence"}],"not_advice":"informational only, not medical advice"}`)
	} else {
		b.WriteString(`{"summary":"2-4 plain-language sentences","key_points":["3-5 points citing concrete numbers/IDs from the tool output"],"caveats":["limitations, e.g. early phase, small N, registry-only signal"],"not_advice":"informational only, not medical advice"}`)
	}
	return b.String()
}

// ---- pre-computed fact sheet -------------------------------------------------

// factTrial is the slice of a trial row the fact sheet derives from.
// HasResults is a pointer so an absent field is distinguishable from false —
// the with/without-results lines are only emitted when EVERY row carries the
// field (a partial count would be exactly the miscounting we're preventing).
// Enrollment is a pointer for the same reason: a row without the key is not
// counted as reporting 0.
type factTrial struct {
	HasResults   *bool  `json:"has_results"`
	Enrollment   *int   `json:"enrollment"`
	SponsorClass string `json:"sponsor_class"`
}

// factDrugSide is the slice of compare's drug_a/drug_b side the fact sheet
// derives from. sample_size is the number of trials the CLI pulled for the
// query — NOT a participant count; observed live, the model read "sample
// size 300" as 300 participants, so the emitted label spells that out.
type factDrugSide struct {
	SampleSize *int `json:"sample_size"`
}

// rankedLine formats {label,count} entries as "Not specified 5, N/A 4, Phase 4 1".
func rankedLine(entries []rankedEntry) string {
	parts := make([]string, 0, len(entries))
	for _, e := range entries {
		parts = append(parts, fmt.Sprintf("%s %d", e.Label, e.Count))
	}
	return strings.Join(parts, ", ")
}

// buildFactSheet derives an authoritative numeric fact block from the CLI
// result (aggregates plus counts over the trials array) so the model never
// has to count anything itself — small models demonstrably miscount ("5
// trials have no results" when all 10 had has_results=false). A missing or
// empty field omits its line entirely: no "0"/"unknown" placeholders, which
// would mislead the model. Returns "" when there is nothing to state.
func buildFactSheet(result any) string {
	var raw []byte
	switch v := result.(type) {
	case []byte:
		raw = v
	case json.RawMessage:
		raw = v
	case string:
		raw = []byte(v)
	default:
		enc, err := json.Marshal(v)
		if err != nil {
			return ""
		}
		raw = enc
	}
	var obj struct {
		Returned          *int          `json:"returned"`
		TotalMatching     *int          `json:"total_matching"`
		SampleSize        *int          `json:"sample_size"`
		PhaseDistribution []rankedEntry `json:"phase_distribution"`
		TopCountries      []rankedEntry `json:"top_countries"`
		Trials            []factTrial   `json:"trials"`
		Results           []factTrial   `json:"results"`
		DrugA             *factDrugSide `json:"drug_a"`
		DrugB             *factDrugSide `json:"drug_b"`
	}
	if err := json.Unmarshal(raw, &obj); err != nil {
		return ""
	}
	rows := obj.Trials
	if len(rows) == 0 {
		rows = obj.Results
	}

	var lines []string
	if obj.Returned != nil {
		lines = append(lines, fmt.Sprintf("- trials returned: %d", *obj.Returned))
	}
	if obj.TotalMatching != nil {
		lines = append(lines, fmt.Sprintf("- total matching: %d", *obj.TotalMatching))
	}
	// sample_size counts trials pulled for the query, never participants —
	// the label must say so or the model states it as an enrollment figure.
	if obj.SampleSize != nil {
		lines = append(lines, fmt.Sprintf("- trials sampled for this analysis (not participant count): %d", *obj.SampleSize))
	}
	if obj.DrugA != nil && obj.DrugA.SampleSize != nil {
		lines = append(lines, fmt.Sprintf("- drug A trials sampled for this analysis (not participant count): %d", *obj.DrugA.SampleSize))
	}
	if obj.DrugB != nil && obj.DrugB.SampleSize != nil {
		lines = append(lines, fmt.Sprintf("- drug B trials sampled for this analysis (not participant count): %d", *obj.DrugB.SampleSize))
	}
	if len(rows) > 0 {
		withRes, counted := 0, 0
		for _, r := range rows {
			if r.HasResults != nil {
				counted++
				if *r.HasResults {
					withRes++
				}
			}
		}
		if counted == len(rows) {
			lines = append(lines,
				fmt.Sprintf("- trials with results reported: %d of %d", withRes, len(rows)),
				fmt.Sprintf("- trials without results: %d of %d", len(rows)-withRes, len(rows)))
		}
	}
	if len(obj.PhaseDistribution) > 0 {
		lines = append(lines, "- phase distribution: "+rankedLine(obj.PhaseDistribution))
	}
	if len(obj.TopCountries) > 0 {
		lines = append(lines, "- top countries: "+rankedLine(obj.TopCountries))
	}
	// The range is over non-zero enrollment only: the CLI marshals a registry
	// record with no enrollment as 0 (live: NCT01089192), so a 0 minimum could
	// be fake. The zeros are counted and stated instead of silently dropped.
	minE, maxE, haveE, zeroE := 0, 0, false, 0
	for _, r := range rows {
		if r.Enrollment == nil {
			continue
		}
		e := *r.Enrollment
		if e == 0 {
			zeroE++
		}
		if e > 0 {
			if !haveE {
				minE, maxE, haveE = e, e, true
				continue
			}
			if e < minE {
				minE = e
			}
			if e > maxE {
				maxE = e
			}
		}
	}
	if haveE && zeroE > 0 {
		lines = append(lines, fmt.Sprintf("- enrollment range (non-zero): %d to %d; %d trials report 0 or no enrollment", minE, maxE, zeroE))
	} else if haveE {
		lines = append(lines, fmt.Sprintf("- enrollment range: %d to %d", minE, maxE))
	}
	classCounts := map[string]int{}
	for _, r := range rows {
		if c := strings.TrimSpace(r.SponsorClass); c != "" {
			classCounts[c]++
		}
	}
	if len(classCounts) > 0 {
		type classCount struct {
			label string
			n     int
		}
		classes := make([]classCount, 0, len(classCounts))
		for l, n := range classCounts {
			classes = append(classes, classCount{l, n})
		}
		sort.Slice(classes, func(i, j int) bool {
			if classes[i].n != classes[j].n {
				return classes[i].n > classes[j].n
			}
			return classes[i].label < classes[j].label
		})
		parts := make([]string, 0, len(classes))
		for _, c := range classes {
			parts = append(parts, fmt.Sprintf("%s %d", c.label, c.n))
		}
		lines = append(lines, "- sponsor classes: "+strings.Join(parts, ", "))
	}

	if len(lines) == 0 {
		return ""
	}
	return "PRE-COMPUTED FACTS (authoritative — use these exact numbers, do NOT recount):\n" +
		strings.Join(lines, "\n")
}

// openAIRequest / anthropicRequest are the minimal wire shapes. temperature is
// deliberately omitted (some providers reject non-default values).
type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// responseFormat is the OpenAI-wire response_format parameter. Sent only when
// providerSpec.JSONFormat is set; the nil pointer keeps the wire bytes of every
// other provider's request identical to before the field existed.
type responseFormat struct {
	Type string `json:"type"`
}

type openAIRequest struct {
	Model          string          `json:"model"`
	Messages       []chatMessage   `json:"messages"`
	ResponseFormat *responseFormat `json:"response_format,omitempty"`
}

// anthropicMaxTokens caps the Anthropic completion. The synthesis schema is
// fixed-size (summary + 3-5 key_points + caveats + not_advice) and does not
// grow with the number of trials; measured output is ~436 tokens, so this
// leaves roughly 4.7x headroom. Raised from 1024 because a truncated reply is
// returned as HTTP 200 with stop_reason "max_tokens" and would otherwise fail
// only later, as a confusing JSON parse error. Raised again to 8192 on
// 2026-11-24 when claude-sonnet-5-5 became the default: Sonnet keeps thinking
// on and thinking counts against this ceiling (Corpova runs Sonnet at 8192).
// It is a ceiling, not a target.
const anthropicMaxTokens = 8192

// anthropicThinkingOffModel is the only model sent thinking disabled: Haiku 5.5
// spent the whole max_tokens on thinking blocks (stop_reason max_tokens). Other
// models are left unchanged; type "enabled" is rejected with HTTP 400. Never
// send it to a 5.6 model: thinking cannot be disabled there (HTTP 400).
const anthropicThinkingOffModel = "claude-haiku-5-5"

// anthropicThinking switches extended thinking.
type anthropicThinking struct {
	Type string `json:"type"`
}

type anthropicRequest struct {
	Model     string             `json:"model"`
	MaxTokens int                `json:"max_tokens"`
	Messages  []chatMessage      `json:"messages"`
	Thinking  *anthropicThinking `json:"thinking,omitempty"`
}

// llmSynthesize makes one chat call to the selected provider and parses the
// structured synthesis. Every returned error is already safe to expose: key
// redacted, control bytes stripped, body truncated.
// Failure kinds for the llm: fail log line. They exist because two failures
// that demand opposite responses were indistinguishable in the log:
// openrouter/free returning nothing until the 60s deadline (the fix is to drop
// that provider — nothing here is wrong) and a model answering promptly with
// prose instead of JSON (a prompt or parser problem). Only elapsed_ms told
// them apart, and only because one happened to land on the timeout, so a
// regression making every response unparseable would have been invisible.
//
// The kind is fixed where the error is built, never inferred from its text:
// rewording a message must not silently reclassify the failure.
const (
	llmFailUnparseable = "unparseable" // a reply arrived but is not the expected JSON
	llmFailUpstream    = "upstream"    // transport, read, timeout, or a 5xx
	llmFailRejected    = "rejected"    // refused before any model work: key, model, quota
	llmFailOther       = "other"       // catch-all; the field is never empty
)

// llmError attaches the kind without touching the message: Error() returns the
// already-sanitized text verbatim, so the client-facing llm_error is unchanged.
type llmError struct {
	kind string
	msg  string
}

func (e *llmError) Error() string { return e.msg }

// timeoutMessage is what the reader sees when the model did not answer
// inside llmTimeout: what happened, and what to do about it.
func timeoutMessage(model string) string {
	return fmt.Sprintf("the model %s did not answer within %d seconds. Slow reasoning models (e.g. deepseek-v4-pro) can exceed this limit; try a faster model such as deepseek-flash or run the search again", model, int(llmTimeout/time.Second))
}

func newLLMError(kind, msg string) error { return &llmError{kind: kind, msg: msg} }

// llmFailKindOf falls back to the catch-all so the log field always has a value.
func llmFailKindOf(err error) string {
	var e *llmError
	if errors.As(err, &e) && e.kind != "" {
		return e.kind
	}
	return llmFailOther
}

// llmPost sends one synthesis request and reads the response. retryable is
// true for a transport or read error and for HTTP 502/503/504 — the outcomes a
// single retry can fix; never for a 4xx, a 500 or a request that could not be
// built.
func llmPost(ctx context.Context, style authStyle, url, key string, body []byte) (status int, respBody []byte, retryable bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return 0, nil, false, newLLMError(llmFailOther, "build request: "+sanitizeLLMError(err.Error(), key))
	}
	req.Header.Set("Content-Type", "application/json")
	if style == styleAnthropic {
		req.Header.Set("x-api-key", key)
		req.Header.Set("anthropic-version", "2023-06-01")
	} else {
		req.Header.Set("Authorization", "Bearer "+key)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		// Transport errors can embed the URL but never the key (it travels in a
		// header); sanitize anyway.
		return 0, nil, true, newLLMError(llmFailUpstream, "request failed: "+sanitizeLLMError(err.Error(), key))
	}
	defer func() { _ = resp.Body.Close() }()
	respBody, err = io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return 0, nil, true, newLLMError(llmFailUpstream, "read response: "+sanitizeLLMError(err.Error(), key))
	}
	switch resp.StatusCode {
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		retryable = true
	}
	return resp.StatusCode, respBody, retryable, nil
}

// llmComplete sends one prompt to the provider and returns the model's text
// and the model name used. It carries the whole transport policy (one retry,
// the llmTimeout, the readable timeout and max_tokens messages) so the full
// synthesis and the label-only review pass fail and succeed the same way.
func llmComplete(ctx context.Context, provider, key, model, prompt string) (string, string, error) {
	spec, ok := providers[provider]
	if !ok { // callers validate first; belt and braces
		return "", "", newLLMError(llmFailRejected, "unknown provider")
	}
	if model == "" {
		model = spec.DefaultModel
	}

	var url string
	var payload any
	switch spec.Style {
	case styleAnthropic:
		url = spec.BaseURL + "/messages"
		areq := anthropicRequest{Model: model, MaxTokens: anthropicMaxTokens, Messages: []chatMessage{{Role: "user", Content: prompt}}}
		if model == anthropicThinkingOffModel {
			areq.Thinking = &anthropicThinking{Type: "disabled"}
		}
		payload = areq
	default:
		url = spec.BaseURL + "/chat/completions"
		reqPayload := openAIRequest{Model: model, Messages: []chatMessage{{Role: "user", Content: prompt}}}
		if spec.JSONFormat {
			reqPayload.ResponseFormat = &responseFormat{Type: "json_object"}
		}
		payload = reqPayload
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return "", "", newLLMError(llmFailOther, fmt.Sprintf("marshal request: %v", err))
	}

	ctx, cancel := context.WithTimeout(ctx, llmTimeout)
	defer cancel()
	// One retry, inside the same llmTimeout context, on a transport error or a
	// 502/503/504: the call has no side effects. Live: a Gemini 503 ("model is
	// currently experiencing high demand") failed the synthesis on one try.
	status, respBody, retryable, err := llmPost(ctx, spec.Style, url, key, body)
	if retryable {
		select {
		case <-time.After(llmRetryWait):
			status, respBody, _, err = llmPost(ctx, spec.Style, url, key, body)
		case <-ctx.Done():
		}
	}
	if err != nil {
		// Live 2026-11-24: deepseek-v4-pro (a slow reasoning model) ran out of
		// the llmTimeout budget and the reader got "read response: context
		// deadline exceeded" — a Go string that says nothing actionable.
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return "", "", newLLMError(llmFailUpstream, timeoutMessage(model))
		}
		return "", "", err
	}
	if status >= 500 {
		// Their side breaking, same bucket as a transport fault. The body is
		// provider JSON, not a message for the user: a fixed text replaces it.
		return "", "", newLLMError(llmFailUpstream, fmt.Sprintf("provider returned HTTP %d (temporarily unavailable)", status))
	}
	if status < 200 || status >= 300 {
		// A 4xx is the provider refusing before any model work — bad key,
		// unknown model, quota. Its sanitized body says which.
		return "", "", newLLMError(llmFailRejected, fmt.Sprintf("provider returned HTTP %d: %s", status, sanitizeLLMError(string(respBody), key)))
	}

	if spec.Style == styleAnthropic && anthropicHitTokenLimit(respBody) {
		// HTTP 200 but the model was cut off mid-sentence: parseSynthesis would
		// report a JSON error and send the reader hunting for a parser bug.
		return "", "", newLLMError(llmFailUnparseable, sanitizeLLMError(
			fmt.Sprintf("model response was cut off: it hit the %d-token output limit (stop_reason \"max_tokens\"); raise anthropicMaxTokens or shorten the prompt", anthropicMaxTokens), key))
	}

	text, err := extractChatText(spec.Style, respBody)
	if err != nil {
		return "", "", newLLMError(llmFailUnparseable, sanitizeLLMError(err.Error(), key))
	}
	return text, model, nil
}

// llmReview is the label-only pass behind "Review next 60": it sends the
// trials of cliJSON (already sliced to the rows to review) and returns only
// the grounded trial_relevance labels with the model name and time.
func llmReview(ctx context.Context, provider, key, model string, inputs []string, cliJSON []byte, anchors string) (*llmSynthesis, error) {
	text, usedModel, err := llmComplete(ctx, provider, key, model, reviewPrompt(inputs, cliJSON, anchors))
	if err != nil {
		return nil, err
	}
	obj, ok := firstBalancedObject(text)
	if !ok {
		return nil, newLLMError(llmFailUnparseable, "unparseable review: no JSON object in model output")
	}
	var syn llmSynthesis
	if err := json.Unmarshal([]byte(obj), &syn); err != nil {
		return nil, newLLMError(llmFailUnparseable, "unparseable review: model output is not valid JSON")
	}
	// Only the labels are kept: a summary the model volunteers here was not
	// asked for and was not grounded.
	out := &llmSynthesis{
		Model:          usedModel,
		GeneratedAt:    time.Now().UTC().Format(time.RFC3339),
		TrialRelevance: cleanTrialRelevance(syn.TrialRelevance, compactForLLM(cliJSON)),
	}
	return out, nil
}

func llmSynthesize(ctx context.Context, provider, key, model, command string, inputs []string, cliJSON []byte) (*llmSynthesis, error) {
	text, model, err := llmComplete(ctx, provider, key, model, synthesisPrompt(command, inputs, cliJSON))
	if err != nil {
		return nil, err
	}
	syn, err := parseSynthesis(text)
	if err != nil {
		return nil, newLLMError(llmFailUnparseable, "unparseable synthesis: "+sanitizeLLMError(err.Error(), key))
	}
	syn.Model = model
	syn.GeneratedAt = time.Now().UTC().Format(time.RFC3339)
	syn.TrialRelevance = cleanTrialRelevance(syn.TrialRelevance, cliJSON)
	// Post-validation against the FULL CLI JSON (pre-compaction): statements
	// referencing NCT IDs, countries, or numbers absent from the source are
	// removed or flagged. Observed live failure this guards against: a caveat
	// citing a nonexistent "Við Norway" trial for a dataset with no Norway.
	// The fact sheet is appended to the validation source so numbers the model
	// correctly copies from PRE-COMPUTED FACTS (derived counts like "3 of 25"
	// that never appear literally in the JSON) are not flagged as unverified.
	groundingSrc := cliJSON
	if fs := buildFactSheet(cliJSON); fs != "" {
		groundingSrc = append(append([]byte{}, cliJSON...), []byte("\n"+fs)...)
	}
	groundSynthesis(syn, groundingSrc)
	return syn, nil
}

// ---- synthesis post-validation (anti-hallucination) --------------------------

var (
	groundNCTRe = regexp.MustCompile(`NCT\d{8}`)
	groundNumRe = regexp.MustCompile(`\d[\d,]*%?`)
	srcNumRe    = regexp.MustCompile(`\d+`)
)

// countrySourceForms maps a canonical country to the spellings that count as
// evidence when found in the source JSON (CT.gov location names plus common
// variants).
var countrySourceForms = map[string][]string{
	"United States":  {"United States", "USA", "U.S."},
	"United Kingdom": {"United Kingdom", "UK", "England", "Scotland", "Wales", "Northern Ireland"},
	"South Korea":    {"Korea"},
	"Czechia":        {"Czechia", "Czech Republic"},
	"Türkiye":        {"Türkiye", "Turkey"},
}

// countryNames is the detection lexicon: names an LLM plausibly writes in a
// synthesis. Detection is word-boundary and case-sensitive (country names are
// capitalized in prose), which keeps common words like "china cabinet" from
// false-matching in lowercase text.
var countryNames = []string{
	"United States", "U.S.A.", "U.S.", "USA", "America",
	"United Kingdom", "U.K.", "Britain", "England", "Scotland", "Wales",
	"China", "Japan", "South Korea", "Korea", "India", "Pakistan", "Bangladesh",
	"Indonesia", "Malaysia", "Singapore", "Thailand", "Vietnam", "Philippines",
	"Taiwan", "Hong Kong", "Israel", "Iran", "Iraq", "Saudi Arabia", "Qatar",
	"United Arab Emirates", "Egypt", "Nigeria", "Kenya", "Ethiopia", "Ghana",
	"South Africa", "Morocco", "Tunisia", "Algeria", "Uganda", "Tanzania",
	"France", "Germany", "Italy", "Spain", "Portugal", "Netherlands", "Belgium",
	"Switzerland", "Austria", "Sweden", "Norway", "Denmark", "Finland", "Iceland",
	"Ireland", "Poland", "Czechia", "Czech Republic", "Slovakia", "Hungary",
	"Romania", "Bulgaria", "Greece", "Croatia", "Serbia", "Slovenia", "Ukraine",
	"Russia", "Belarus", "Estonia", "Latvia", "Lithuania", "Türkiye", "Turkey",
	"Canada", "Mexico", "Brazil", "Argentina", "Chile", "Colombia", "Peru",
	"Venezuela", "Ecuador", "Uruguay", "Cuba", "Australia", "New Zealand",
}

// countryDetectRe matches any lexicon name on word boundaries. Longer names
// are listed before their substrings (e.g. "South Korea" before "Korea") so
// the longest form wins.
var countryDetectRe = func() *regexp.Regexp {
	quoted := make([]string, 0, len(countryNames))
	for _, n := range countryNames {
		quoted = append(quoted, regexp.QuoteMeta(n))
	}
	return regexp.MustCompile(`(^|[^A-Za-z])(` + strings.Join(quoted, "|") + `)($|[^A-Za-z])`)
}()

// countryEvidenceForms returns the spellings that count as source evidence for
// a country name detected in synthesis text.
func countryEvidenceForms(name string) []string {
	switch name {
	case "U.S.", "U.S.A.", "USA", "America":
		name = "United States"
	case "U.K.", "Britain":
		name = "United Kingdom"
	case "Korea":
		name = "South Korea"
	}
	if forms, ok := countrySourceForms[name]; ok {
		return forms
	}
	return []string{name}
}

// ungroundedTokens returns every NCT ID, country name, and number in text that
// has no supporting occurrence in the source JSON. Percentages are exempt
// (the model may legitimately compute them from grounded counts), as are
// single-digit numbers (too noisy to police).
func ungroundedTokens(text, src, srcLower string, srcNums map[string]bool) []string {
	var probs []string
	seen := map[string]bool{}
	flag := func(tok string) {
		if !seen[tok] {
			seen[tok] = true
			probs = append(probs, tok)
		}
	}
	for _, id := range groundNCTRe.FindAllString(text, -1) {
		if !strings.Contains(src, id) {
			flag(id)
		}
	}
	for _, m := range countryDetectRe.FindAllStringSubmatch(text, -1) {
		name := m[2]
		grounded := false
		for _, form := range countryEvidenceForms(name) {
			if strings.Contains(srcLower, strings.ToLower(form)) {
				grounded = true
				break
			}
		}
		if !grounded {
			flag(name)
		}
	}
	for _, m := range groundNumRe.FindAllString(text, -1) {
		if strings.HasSuffix(m, "%") {
			continue
		}
		n := strings.ReplaceAll(m, ",", "")
		if len(n) < 2 {
			continue
		}
		if !srcNums[n] {
			flag(m)
		}
	}
	return probs
}

// groundSynthesis validates the parsed synthesis against the full CLI JSON:
// key points and caveats containing ungrounded references are DROPPED; a
// summary containing them is kept (it is one prose unit) but flagged. Either
// action sets GroundingNote, which the UI renders as a visible warning, so an
// unverified claim never appears in a factual tone without one.
func groundSynthesis(syn *llmSynthesis, source []byte) {
	src := string(source)
	srcLower := strings.ToLower(src)
	srcNums := map[string]bool{}
	for _, n := range srcNumRe.FindAllString(src, -1) {
		srcNums[n] = true
	}
	var flagged []string
	dropped := 0
	keep := func(items []string) []string {
		out := items[:0]
		for _, s := range items {
			if probs := ungroundedTokens(s, src, srcLower, srcNums); len(probs) > 0 {
				flagged = append(flagged, probs...)
				dropped++
				continue
			}
			out = append(out, s)
		}
		return out
	}
	syn.KeyPoints = keep(syn.KeyPoints)
	syn.Caveats = keep(syn.Caveats)
	summaryProbs := ungroundedTokens(syn.Summary, src, srcLower, srcNums)
	flagged = append(flagged, summaryProbs...)

	if dropped == 0 && len(summaryProbs) == 0 {
		return
	}
	uniq := make([]string, 0, len(flagged))
	seen := map[string]bool{}
	for _, f := range flagged {
		if !seen[f] {
			seen[f] = true
			uniq = append(uniq, f)
		}
	}
	list := strings.Join(uniq, ", ")
	if len(list) > 160 {
		list = list[:160] + "…"
	}
	note := "Post-validation: "
	if dropped > 0 {
		note += fmt.Sprintf("%d AI statement(s) removed for referencing data not present in the tool output", dropped)
	}
	if len(summaryProbs) > 0 {
		if dropped > 0 {
			note += "; "
		}
		note += "the summary contains unverified references — treat with caution"
	}
	note += " (unverified: " + list + ")."
	syn.GroundingNote = note
}

// anthropicHitTokenLimit reports whether an Anthropic response was truncated
// by the output token limit. The response structs elsewhere in this file do not
// carry stop_reason, so it is decoded here on its own; a body that does not
// parse is left to extractChatText to report.
func anthropicHitTokenLimit(body []byte) bool {
	var r struct {
		StopReason string `json:"stop_reason"`
	}
	if err := json.Unmarshal(body, &r); err != nil {
		return false
	}
	return r.StopReason == "max_tokens"
}

// extractChatText pulls the assistant text out of the provider response.
func extractChatText(style authStyle, body []byte) (string, error) {
	if style == styleAnthropic {
		var r struct {
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		}
		if err := json.Unmarshal(body, &r); err != nil {
			return "", errors.New("invalid provider response JSON")
		}
		var sb strings.Builder
		for _, c := range r.Content {
			if c.Type == "text" {
				sb.WriteString(c.Text)
			}
		}
		if sb.Len() > 0 {
			return sb.String(), nil
		}
		return "", errors.New("provider response contained no text content")
	}
	var r struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(body, &r); err != nil {
		return "", errors.New("invalid provider response JSON")
	}
	if len(r.Choices) == 0 || r.Choices[0].Message.Content == "" {
		return "", errors.New("provider response contained no choices")
	}
	return r.Choices[0].Message.Content, nil
}

// parseSynthesis parses the model's JSON output, tolerating markdown fences
// and surrounding prose, then normalizes the fields: a non-empty summary is
// required, list lengths are capped, and the not-advice line is enforced.
func parseSynthesis(text string) (*llmSynthesis, error) {
	obj, ok := firstBalancedObject(text)
	if !ok {
		return nil, errors.New("no JSON object in model output")
	}
	var syn llmSynthesis
	if err := json.Unmarshal([]byte(obj), &syn); err != nil {
		return nil, errors.New("model output is not valid JSON")
	}
	syn.Summary = strings.TrimSpace(syn.Summary)
	if syn.Summary == "" {
		return nil, errors.New("model output missing summary")
	}
	syn.KeyPoints = cleanStringList(syn.KeyPoints, 5)
	syn.Caveats = cleanStringList(syn.Caveats, 8)
	syn.NotAdvice = strings.TrimSpace(syn.NotAdvice)
	if syn.NotAdvice == "" {
		syn.NotAdvice = defaultNotAdvice
	}
	// Some models echo the schema back: field names ("not_advice") or the
	// not-advice sentence land as list items. Strip those artifacts.
	syn.KeyPoints = stripFieldArtifacts(syn.KeyPoints, syn.NotAdvice)
	syn.Caveats = stripFieldArtifacts(syn.Caveats, syn.NotAdvice)
	return &syn, nil
}

// synthesisFieldNames are the response-schema keys a confused model sometimes
// emits as list CONTENT; any list item exactly matching one is an artifact.
var synthesisFieldNames = map[string]bool{
	"summary": true, "key_points": true, "caveats": true,
	"not_advice": true, "model": true, "grounding_note": true,
	"trial_relevance": true, "generated_at": true,
}

// normalizeSentence canonicalizes a sentence for duplicate comparison:
// lowercase, whitespace collapsed, trailing punctuation stripped.
func normalizeSentence(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.Trim(s, ".!?—-– ")
	return strings.Join(strings.Fields(s), " ")
}

// stripFieldArtifacts removes schema echoes and duplicates from a synthesis
// list: items that exactly match a known field name, single-token items with
// no space (field-name-like fragments, never a real sentence), items that
// essentially repeat the not_advice line, and repeated sentences within the
// same list.
func stripFieldArtifacts(items []string, notAdvice string) []string {
	seen := map[string]bool{normalizeSentence(notAdvice): true}
	out := items[:0]
	for _, s := range items {
		trimmed := strings.TrimSpace(s)
		if synthesisFieldNames[strings.ToLower(trimmed)] {
			continue
		}
		if !strings.ContainsAny(trimmed, " \t") {
			continue
		}
		n := normalizeSentence(trimmed)
		if n == "" || seen[n] {
			continue
		}
		seen[n] = true
		out = append(out, s)
	}
	return out
}

// cleanStringList trims entries, drops blanks, and caps the list length so a
// runaway model response can't bloat the payload.
func cleanStringList(in []string, max int) []string {
	out := make([]string, 0, len(in))
	for _, s := range in {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if len(s) > 500 {
			s = s[:500]
		}
		out = append(out, s)
		if len(out) >= max {
			break
		}
	}
	return out
}

// sanitizeLLMError makes an upstream diagnostic safe for clients and logs:
// exact key redaction, control bytes stripped, hard length cap.
func sanitizeLLMError(s, key string) string {
	s = redact(s, key)
	s = strings.Map(func(r rune) rune {
		if r < 0x20 && r != '\n' {
			return ' '
		}
		return r
	}, s)
	s = strings.ReplaceAll(s, "\n", " ")
	if len(s) > 240 {
		s = s[:240] + "…"
	}
	return strings.TrimSpace(s)
}

// validateModel enforces the opaque-token rules for the caller-supplied model
// override: trimmed, ≤128 chars, no whitespace or control characters. Returns
// the normalized model and "" on success, or an error message (which never
// echoes the value — the model field is treated as sensitive-adjacent input).
func validateModel(model string) (string, string) {
	model = strings.TrimSpace(model)
	if model == "" {
		return "", ""
	}
	if len(model) > 128 {
		return "", "model must be at most 128 characters"
	}
	for _, r := range model {
		if r <= 0x20 || r == 0x7f {
			return "", "model must not contain whitespace or control characters"
		}
	}
	return model, ""
}

// firstBalancedObject returns the first balanced {...} object in s. Braces
// inside JSON strings (including after a \" escape) do not count.
func firstBalancedObject(s string) (string, bool) {
	start := strings.IndexByte(s, '{')
	if start < 0 {
		return "", false
	}
	depth, inStr, esc := 0, false, false
	for i := start; i < len(s); i++ {
		c := s[i]
		if inStr {
			switch {
			case esc:
				esc = false
			case c == '\\':
				esc = true
			case c == '"':
				inStr = false
			}
			continue
		}
		switch c {
		case '"':
			inStr = true
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return s[start : i+1], true
			}
		}
	}
	return "", false
}
