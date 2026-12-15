// Command clinical-trials-web is a thin standalone HTTP wrapper around the
// clinical-trials CLI. It exposes ONE endpoint per command group (6 total) and
// routes to the ~30 CLI subcommands, assembling each command's real positional
// arguments (verified from `--help`, NOT the guessed flag names). The CLI is
// always keyless/heuristic — it never calls an LLM. When the caller supplied a
// BYOK (bring-your-own-key) key, this server makes ONE in-process
// chat-completions call (providers.go) to synthesize the CLI's JSON into a
// plain-language summary. Each caller uses their own LLM key; the server never
// holds a key of its own.
//
// SECURITY MODEL (enforced below and in providers.go, do not weaken):
//   - The BYOK key arrives in the X-LLM-Key request header and lives in memory
//     only for the duration of one request and one outbound HTTPS call.
//   - The key is NEVER logged, printed, persisted, written to the server's own
//     process environment, or passed to the child CLI. buildChildEnv() strips
//     every known provider key out of os.Environ(), so a key set in the
//     server's own environment can never leak into the child either.
//   - Any CLI stderr or LLM provider diagnostic surfaced to the client passes
//     through redact()/sanitizeLLMError(), which remove the key substring so a
//     key echoed in an error can never escape.
package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
	"unicode"
)

func cliBinaryPath() string {
	if p := strings.TrimSpace(os.Getenv("CLI_BIN")); p != "" {
		return p
	}
	name := "clinical-trials-pp-cli"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return filepath.Join("bin", name)
}

// allProviderEnvVars is every provider key env var a CLI might conceivably
// read. buildChildEnv strips ALL of them from the inherited environment so the
// child never sees any provider key — the child is always keyless; LLM calls
// happen in-process (providers.go).
var allProviderEnvVars = []string{
	"ANTHROPIC_API_KEY",
	"OPENAI_API_KEY",
	"GEMINI_API_KEY",
	"GROQ_API_KEY",
	"MISTRAL_API_KEY",
}

// request carries every field any group body might send. Each command's spec
// picks the ones it needs as ordered positional arguments.
type request struct {
	Command   string `json:"command"`
	Provider  string `json:"provider"`
	Model     string `json:"model"`
	Query     string `json:"query"`
	Nctid     string `json:"nctid"`
	Condition string `json:"condition"`
	Drug1     string `json:"drug1"`
	Drug2     string `json:"drug2"`
	Area      string `json:"area"`
	Term      string `json:"term"`
	Drug      string `json:"drug"`
	Resource  string `json:"resource"`
	ID        string `json:"id"`
	File      string `json:"file"`
	Format    string `json:"format"`
	Interface string `json:"interface"`
	Text      string `json:"text"`
	Limit     int    `json:"limit"`
	// ReviewOffset > 0 turns a search into a label-only review pass over the
	// trials from that index on (the "Review next 60" button): the CLI runs
	// again, the model labels results[offset : offset+60], and only
	// llm_synthesis.trial_relevance is of interest to the caller.
	ReviewOffset int `json:"review_offset"`
	// ReviewAnchors (review passes only) are labels the page already holds for
	// trials before ReviewOffset: id + label only. The server adds the trial
	// text from its own CLI run, so the next pass applies the same standard
	// (live 2026-11-25: pass 1 called 4 IVF+aspirin trials partial, pass 2
	// called 4 similar ones on_topic).
	ReviewAnchors []reviewAnchor `json:"review_anchors"`
}

// firstNonEmpty returns the first non-blank of the given values (trimmed).
func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

// cmdSpec describes how to turn a request into a CLI invocation for one command.
//
//	build   -> ordered positional args (after the subcommand); error if a
//	           required input is missing.
//	limit   -> append --limit <n> when the caller supplied one.
//	format  -> append --format <v> when the caller supplied one (only for the
//	           commands that actually accept it).
type cmdSpec struct {
	build  func(r request) ([]string, error)
	limit  bool
	format bool
}

// target resolves the single free-text/identifier positional shared by the
// analysis commands (nct-id, condition, drug, or query — whatever was sent).
func target(r request) string {
	return firstNonEmpty(r.Nctid, r.Condition, r.Query, r.Drug, r.Term, r.Area)
}

func req1(name, val string) ([]string, error) {
	if strings.TrimSpace(val) == "" {
		return nil, fmt.Errorf("%s is required", name)
	}
	return []string{strings.TrimSpace(val)}, nil
}

// groups maps each group endpoint to the commands it may run. This is also the
// allow-list: /api/system can never invoke `search`.
var groups = map[string]map[string]cmdSpec{
	"search-discovery": {
		"search":   {build: func(r request) ([]string, error) { return req1("query", r.Query) }, limit: true},
		"digest":   {build: func(r request) ([]string, error) { return req1("query", firstNonEmpty(r.Query, r.Term)) }, limit: true},
		"similar":  {build: func(r request) ([]string, error) { return req1("nct-id", firstNonEmpty(r.Nctid, r.Query)) }, limit: true},
		"hotspots": {build: func(r request) ([]string, error) { return req1("condition", firstNonEmpty(r.Condition, r.Query)) }},
		"phase3":   {build: func(r request) ([]string, error) { return req1("condition", firstNonEmpty(r.Condition, r.Query)) }, limit: true},
	},
	"trial-analysis": {
		"risk":             {build: func(r request) ([]string, error) { return req1("nct-id", target(r)) }},
		"forecast":         {build: func(r request) ([]string, error) { return req1("nct-id", target(r)) }},
		"enrollment-check": {build: func(r request) ([]string, error) { return req1("nct-id", target(r)) }},
		"evidence":         {build: func(r request) ([]string, error) { return req1("nct-id-or-term", target(r)) }, limit: true},
		"safety": {build: func(r request) ([]string, error) {
			return req1("drug", firstNonEmpty(r.Drug, r.Condition, r.Query, r.Nctid))
		}, limit: true},
		"timeline": {build: func(r request) ([]string, error) { return req1("nct-id", target(r)) }},
	},
	"comparison": {
		"compare": {build: func(r request) ([]string, error) {
			a, b := strings.TrimSpace(r.Drug1), strings.TrimSpace(r.Drug2)
			if a == "" || b == "" {
				return nil, errors.New("drug1 and drug2 are required")
			}
			return []string{a, b}, nil
		}},
		"sponsors": {build: func(r request) ([]string, error) { return req1("area", firstNonEmpty(r.Area, r.Query, r.Condition)) }, limit: true},
		"velocity": {build: func(r request) ([]string, error) { return req1("area", firstNonEmpty(r.Area, r.Query, r.Condition)) }},
	},
	"recruiting-watch": {
		"recruiting": {build: func(r request) ([]string, error) { return req1("condition", firstNonEmpty(r.Condition, r.Query)) }, limit: true},
		"watch":      {build: func(r request) ([]string, error) { return req1("term", firstNonEmpty(r.Term, r.Condition, r.Query)) }},
		// tail streams by polling; over request/response it runs until the
		// server's context timeout. Routed for completeness — resource optional.
		"tail": {build: func(r request) ([]string, error) {
			if s := firstNonEmpty(r.Resource, r.Query); s != "" {
				return []string{s}, nil
			}
			return []string{}, nil
		}},
	},
	"data-management": {
		// sync and import were removed from the public API (OWASP API5: no
		// role check behind forward_auth kind=base); run them locally with the CLI.
		"export":      {build: func(r request) ([]string, error) { return req1("resource", r.Resource) }, limit: true, format: true},
		"export-fhir": {build: func(r request) ([]string, error) { return req1("nct-id", target(r)) }, format: true},
	},
	"system": {
		"health":                     {build: noArgs},
		"doctor":                     {build: noArgs},
		"analytics":                  {build: noArgs},
		"agent-context":              {build: noArgs},
		"version":                    {build: noArgs},
		"clinicaltrials-gov-version": {build: noArgs},
		"api":                        {build: func(r request) ([]string, error) { return optArg(r.Interface), nil }},
		"feedback":                   {build: func(r request) ([]string, error) { return optArg(r.Text), nil }},
	},
}

func noArgs(request) ([]string, error) { return []string{}, nil }
func optArg(v string) []string {
	if s := strings.TrimSpace(v); s != "" {
		return []string{s}
	}
	return []string{}
}

// requestBudget is the whole-request deadline a CLI-backed endpoint gets. It
// covers the child CLI run AND the optional LLM synthesis, which derives its
// own narrower llmTimeout from this context rather than starting a fresh one.
// It was written inline at the call site; naming it here is what lets
// srvWriteTimeout below be derived from it rather than guessed.
const requestBudget = 120 * time.Second

// Server-side timeouts. ReadHeaderTimeout was the only one set, which left the
// request BODY with no deadline at all: a size limit is not a time limit, and a
// client that sends its body one byte per minute holds a handler goroutine for
// as long as it likes. Caddy fronts this app in production and sets no request
// timeout of its own, so this is the only place the limit exists.
//
// WriteTimeout is the one that must not be guessed. It covers the whole
// response, and a request is allowed requestBudget to produce it, so anything
// at or below that would cut off legitimate slow analyses rather than attacks
// — and only the slowest ones, intermittently, which is far harder to diagnose
// than the exposure being closed.
const (
	srvReadHeaderTimeout = 10 * time.Second
	// The body is a small JSON object. Thirty seconds is far more than a real
	// client needs and far less than a slow-loris attacker wants.
	srvReadTimeout = 30 * time.Second
	// The full request budget plus room to write the response.
	srvWriteTimeout = requestBudget + 30*time.Second
	// Keep-alive connections that go quiet are released rather than held.
	srvIdleTimeout = 120 * time.Second
)

// newMux is the route table main() serves; the tests use it too, so a route
// missing here fails a test instead of only the deployed server.
func newMux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/", handleRoot)
	for group := range groups {
		g := group
		mux.HandleFunc("/api/"+g, func(w http.ResponseWriter, r *http.Request) { handleGroup(w, r, g) })
	}
	// Outside /api/: Caddy forward_auth covers /api/* only. The exact pattern
	// wins over the "/" catch-all.
	mux.HandleFunc("/version", handleVersion)
	mux.HandleFunc("/csp-report", handleCSPReport)
	mux.Handle("/mcp", newMCPHandler())
	return mux
}

func main() {
	addr := "127.0.0.1:8091"
	if a := strings.TrimSpace(os.Getenv("ADDR")); a != "" {
		addr = a
	} else if p := strings.TrimSpace(os.Getenv("PORT")); p != "" {
		addr = "0.0.0.0:" + p
	}
	srv := &http.Server{
		Addr:              addr,
		Handler:           newMux(),
		ReadHeaderTimeout: srvReadHeaderTimeout,
		ReadTimeout:       srvReadTimeout,
		WriteTimeout:      srvWriteTimeout,
		IdleTimeout:       srvIdleTimeout,
	}
	log.Printf("clinical-trials-web listening on %s (CLI: %s, slots=%d)", addr, cliBinaryPath(), cliSem.capacity())
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("server error: %v", err)
	}
}

// browserConfig is the bootstrap payload /config.json hands to the page so it
// can build its Supabase client. SupabaseAnonKey is the PUBLISHABLE
// (browser-side) key, never the secret one: it is designed to be visible in a
// browser and Row Level Security is what protects the data. It is still never
// logged.
//
// This is the auth/quota credential only. It has nothing to do with the BYOK
// LLM key, which never leaves the X-LLM-Key request header (see the security
// note at the top of this file) — the two must never be conflated.
type browserConfig struct {
	SupabaseURL     string `json:"supabase_url"`
	SupabaseAnonKey string `json:"supabase_anon_key"`
	// Providers carries the model registry (providers.go) so the page never
	// keeps its own copy of the defaults. Public data: model names only.
	Providers map[string]browserProvider `json:"providers"`
}

type browserProvider struct {
	DefaultModel string   `json:"default_model"`
	Models       []string `json:"models"`
}

// browserProviders is the page's view of the registry. Built per request: it
// is a dozen entries, and a cached copy is one more thing that could drift.
func browserProviders() map[string]browserProvider {
	out := make(map[string]browserProvider, len(providers))
	for name, spec := range providers {
		out[name] = browserProvider{DefaultModel: spec.DefaultModel, Models: spec.Models}
	}
	return out
}

func handleRoot(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	// Kept FIRST in this switch on purpose: "/" falls through to "/healthz"
	// when index.html cannot be read, and fallthrough goes to whichever case is
	// next in source order — inserting anything between those two would silently
	// reroute the fallback.
	case "/config.json":
		// Deliberately NOT under /api/: Caddy protects /api/* with forward_auth,
		// and the page needs this config BEFORE it can sign anyone in. Serving it
		// from a protected path would make the requirement circular and force a
		// special-case exception into the Caddy matcher.
		//
		// A missing variable is not an error. An empty pair with status 200 is a
		// valid answer that puts the page into unauthenticated mode, which is what
		// keeps local development and the current deployment working until the
		// environment is set.
		//
		// supabaseConfig (csp_report.go) keeps the old rule (TrimSpace both, and
		// both empty when either is) and is the same source as the enforcing
		// connect-src origin on the index page.
		supaURL, supaKey, _ := supabaseConfig()
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		// Never cache: a stale key surviving a key rotation would be hard to
		// diagnose from the browser side.
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(browserConfig{SupabaseURL: supaURL, SupabaseAnonKey: supaKey, Providers: browserProviders()})
	case "/", "/index.html":
		if data, err := os.ReadFile("index.html"); err == nil {
			// Fail closed: without a fresh nonce there is no page and no policy.
			// Return here: falling through would answer the health check's "ok".
			var nb [16]byte
			if _, err := nonceRandRead(nb[:]); err != nil {
				log.Printf("csp nonce: %v", err)
				writeError(w, http.StatusInternalServerError, "internal error")
				return
			}
			nonce := base64.RawStdEncoding.EncodeToString(nb[:])
			data = bytes.ReplaceAll(data, []byte(nonceMarker), []byte(nonce))
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			// Never stored, so a deploy is visible on the next load and a cached
			// copy cannot replay one nonce to every visitor.
			w.Header().Set("Cache-Control", "no-store")
			// One enforcing header: scripts, styles and connect-src; violations
			// go to POST /csp-report.
			_, _, origin := supabaseConfig()
			w.Header().Set(cspHeaderName, contentSecurityPolicy(nonce)+cspConnectSrc(origin))
			w.Header().Set("Reporting-Endpoints", `csp="/csp-report"`)
			_, _ = w.Write(data)
			return
		}
		fallthrough
	case "/healthz":
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte("ok"))
	default:
		http.NotFound(w, r)
	}
}

// setCORS adds the CORS headers every /api response needs. Browsers refuse
// fetch() responses without these ("Failed to fetch") even same-origin in some
// embed/proxy setups, and error responses need them too or the browser hides
// the JSON error body.
func setCORS(w http.ResponseWriter) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Methods", "POST, GET, OPTIONS")
	// Authorization is the auth/quota layer's bearer token — a different
	// credential from X-LLM-Key, listed here for the same reason the others are:
	// in an embed/proxy setup the request is cross-origin, and a header missing
	// from this list fails the preflight outright.
	w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-LLM-Key, X-LLM-Provider")
}

// preflight handles the CORS preflight OPTIONS request. Returns true when the
// request was a preflight and has been fully answered.
func preflight(w http.ResponseWriter, r *http.Request) bool {
	if r.Method != http.MethodOptions {
		return false
	}
	w.WriteHeader(http.StatusOK)
	return true
}

// LLM synthesis is an ALLOWLIST (fail-safe default): only groups in llmGroups
// get a summary with a BYOK key. An unlisted or forgotten group gets no LLM
// call, so it fails closed and costs the caller nothing.
// noLLMGroups records the explicit "no" decisions, so the completeness test
// can tell "decided no" from "forgotten":
//   - data-management (export/export-fhir) moves data around;
//   - system returns diagnostics, static info or feedback receipts.
//
// noLLMCmds: tail polls a stream; a summary adds nothing over the raw output.
var llmGroups = map[string]bool{
	"search-discovery": true,
	"trial-analysis":   true,
	"comparison":       true,
	"recruiting-watch": true,
}
var noLLMGroups = map[string]bool{"data-management": true, "system": true}
var noLLMCmds = map[string]bool{"tail": true}

// skipLLM reports whether the LLM synthesis is skipped for group/cmd.
func skipLLM(group, cmd string) bool { return !llmGroups[group] || noLLMCmds[cmd] }

func handleGroup(w http.ResponseWriter, r *http.Request, group string) {
	setCORS(w)
	if preflight(w, r) {
		return
	}
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "use POST")
		return
	}
	cmds := groups[group]

	var req request
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return
	}
	if err := checkTextLengths(req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	cmd := strings.TrimSpace(req.Command)
	spec, ok := cmds[cmd]
	if !ok {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("unknown command %q for group %q; allowed: %s",
			cmd, group, strings.Join(sortedKeys(cmds), ", ")))
		return
	}

	pos, err := spec.build(req)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	// Assemble argv: <command> <positional...> --json [--limit N] [--format F].
	args := append([]string{cmd}, pos...)
	args = append(args, "--json")
	if spec.limit && req.Limit > 0 {
		if req.Limit > 200 {
			req.Limit = 200
		}
		args = append(args, "--limit", fmt.Sprintf("%d", req.Limit))
	}
	if spec.format && strings.TrimSpace(req.Format) != "" {
		args = append(args, "--format", strings.TrimSpace(req.Format))
	}

	b, ok := extractBYOK(w, r, req.Provider, req.Model)
	if !ok {
		return
	}
	if req.ReviewOffset != 0 {
		// A review pass is only meaningful for a keyed trial-list command;
		// refusing early avoids a CLI run whose result nobody would read.
		if req.ReviewOffset < 0 || !relevanceCmds[cmd] || b.key == "" {
			writeError(w, http.StatusBadRequest, "review_offset needs a search or recruiting list with an AI key and a positive offset")
			return
		}
	}
	runCLI(w, r, b, group, cmd, pos, args, req.ReviewOffset, req.ReviewAnchors)
}

// ---- BYOK + exec (shared) ---------------------------------------------------

// byok holds the per-request BYOK decision: the validated provider name, the
// key, and the (validated, possibly empty) model override. A zero byok means
// keyless — the CLI's heuristic output is returned as-is.
type byok struct {
	provider string
	key      string
	model    string
}

// extractBYOK reads the X-LLM-Key header, resolves the provider (from the
// bodyProvider argument, falling back to the X-LLM-Provider header), and
// validates the optional model override. It returns the byok decision and true
// on success; on a client error it writes the response and returns false so
// the caller stops. When no key is supplied it succeeds with a keyless
// decision. The key is used ONLY by the in-process LLM call (providers.go) —
// it never reaches the child CLI in any form.
func extractBYOK(w http.ResponseWriter, r *http.Request, bodyProvider, bodyModel string) (byok, bool) {
	// The model override is validated even on keyless requests so a malformed
	// value fails the same way regardless of key presence. Its value is never
	// echoed back or logged.
	model, errMsg := validateModel(bodyModel)
	if errMsg != "" {
		writeError(w, http.StatusBadRequest, errMsg)
		return byok{}, false
	}
	// Key from header only (never from body — a key in a JSON body is easier to
	// accidentally log).
	key := strings.TrimSpace(r.Header.Get("X-LLM-Key"))
	if key == "" {
		return byok{}, true
	}
	provider := strings.ToLower(firstNonEmpty(bodyProvider, r.Header.Get("X-LLM-Provider")))
	if provider == "" {
		writeError(w, http.StatusBadRequest, "X-LLM-Key supplied but no provider; set \"provider\" in body or X-LLM-Provider header")
		return byok{}, false
	}
	if _, ok := providers[provider]; !ok {
		writeError(w, http.StatusBadRequest, "unknown provider "+quoteToken(provider)+"; supported: "+supportedProviders)
		return byok{}, false
	}
	return byok{provider: provider, key: key, model: model}, true
}

// runCLI executes the CLI (always keyless), then — when a BYOK key was
// supplied and the command benefits from it — performs the in-process LLM
// synthesis over the CLI's JSON output plus the user's free-text inputs and
// merges it into the response. The CLI result is always returned verbatim; an
// LLM failure never fails the request — the response degrades to
// llm_source:"keyless" plus a redacted llm_error.
func runCLI(w http.ResponseWriter, r *http.Request, b byok, group, cmd string, inputs, args []string, reviewOffset int, anchors []reviewAnchor) {
	waitStart := time.Now()
	err := cliSem.acquire(r.Context())
	waitMS := time.Since(waitStart).Milliseconds()
	if err != nil {
		log.Printf("cli: busy cmd=%s wait_ms=%d err=%v", cmd, waitMS, err)
		if errors.Is(err, errCLIBusy) {
			w.Header().Set("Retry-After", strconv.Itoa(cliSlotRetryAfter))
		}
		writeError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	defer cliSem.release()

	ctx, cancel := context.WithTimeout(r.Context(), requestBudget)
	defer cancel()

	// #nosec G204 -- args are a fixed subcommand plus user text as discrete argv
	// elements (no shell); the child env carries no keys at all.
	c := exec.CommandContext(ctx, cliBinaryPath(), args...)
	c.Env = buildChildEnv()

	var stdout, stderr bytes.Buffer
	c.Stdout = &stdout
	c.Stderr = &stderr

	runStart := time.Now()
	runErr := c.Run()
	elapsed := time.Since(runStart).Milliseconds()
	if runErr != nil {
		// err=exec only: the message below is redacted for the client, but that
		// redaction depends on b.key being non-empty — a keyless request would
		// put raw stderr in the log.
		log.Printf("cli: fail cmd=%s wait_ms=%d elapsed_ms=%d err=exec", cmd, waitMS, elapsed)
		msg := redact(strings.TrimSpace(stderr.String()), b.key)
		if msg == "" {
			msg = redact(runErr.Error(), b.key)
		}
		writeError(w, http.StatusBadGateway, "CLI failed: "+msg)
		return
	}

	raw := bytes.TrimSpace(stdout.Bytes())
	log.Printf("cli: ok cmd=%s wait_ms=%d elapsed_ms=%d bytes=%d json=%t", cmd, waitMS, elapsed, len(raw), json.Valid(raw))
	var result json.RawMessage
	if json.Valid(raw) {
		result = raw
		// Registry text arrives HTML-escaped (Sjogren&#39;s); decode it once
		// before the gate, the LLM prompt and the response.
		result = decodeEntities(result)
		// Web-side relevance gate (search only): partition off-topic trials
		// out of result.results BEFORE both display and the LLM prompt below.
		// Best-effort — any doubt passes the JSON through unchanged.
		if group == "search-discovery" && relevanceGatedCmds[cmd] && len(inputs) > 0 {
			result = relevanceGate(result, inputs[0])
			var gated struct {
				FilteredCount int `json:"filtered_count"`
			}
			// Best-effort: absent or unparseable filtered_count logs as 0.
			_ = json.Unmarshal(result, &gated)
			log.Printf("gate: cmd=%s kept_bytes=%d filtered_count=%d", cmd, len(result), gated.FilteredCount)
		}
		// Rebuild phase_distribution so its counts always sum to the number of
		// trials returned (the CLI skips phaseless trials and double-counts
		// multi-phase ones). Pass-through when the shape doesn't apply.
		result = normalizePhaseDistribution(result)
		// Ensure every trial object carries a "phase" key, so Python/R
		// consumers never hit a KeyError on phaseless (observational,
		// technology) rows. Pass-through when the shape does not apply.
		result = normalizeTrialPhase(result)
	} else {
		// Some commands (version, help) print plain text; wrap it so the
		// response stays valid JSON instead of erroring.
		result, _ = json.Marshal(map[string]string{"output": string(raw)})
	}

	resp := map[string]any{
		"group":      group,
		"command":    cmd,
		"llm_source": "keyless",
		"result":     result,
	}
	if b.key != "" && !skipLLM(group, cmd) {
		// payload_bytes is here to be greppable against the gate's kept_bytes:
		// if a change ever lets filtered_out back into the prompt, the two
		// numbers converge instead of the payload staying the smaller one.
		llmResult := stripFilteredOut(result)
		var (
			syn        *llmSynthesis
			err        error
			reviewedTo int
		)
		llmStart := time.Now()
		if reviewOffset > 0 {
			slice, total, ok := sliceResults(llmResult, reviewOffset)
			if !ok {
				writeError(w, http.StatusBadRequest, fmt.Sprintf("review_offset %d is beyond the %d returned trials", reviewOffset, total))
				return
			}
			reviewedTo = reviewOffset + resultsLen(slice)
			anchorText, anchorCount := reviewAnchorLines(llmResult, reviewOffset, anchors)
			log.Printf("llm: review provider=%s cmd=%s offset=%d payload_bytes=%d anchors=%d", b.provider, cmd, reviewOffset, len(slice), anchorCount)
			syn, err = llmReview(ctx, b.provider, b.key, b.model, inputs, slice, anchorText)
		} else {
			if relevanceCmds[cmd] {
				// The first pass shows the model results[0:maxEntriesForLLM].
				reviewedTo = resultsLen(llmResult)
				if reviewedTo > maxEntriesForLLM {
					reviewedTo = maxEntriesForLLM
				}
			}
			log.Printf("llm: call provider=%s cmd=%s payload_bytes=%d", b.provider, cmd, len(llmResult))
			syn, err = llmSynthesize(ctx, b.provider, b.key, b.model, cmd, inputs, llmResult)
		}
		llmElapsed := time.Since(llmStart).Milliseconds()
		if err != nil {
			// Already sanitized/redacted by providers.go; safe for client + log-free.
			// The log gets duration and provider only — never the message.
			log.Printf("llm: fail provider=%s cmd=%s elapsed_ms=%d kind=%s", b.provider, cmd, llmElapsed, llmFailKindOf(err))
			resp["llm_error"] = err.Error()
		} else {
			log.Printf("llm: ok provider=%s cmd=%s elapsed_ms=%d", b.provider, cmd, llmElapsed)
			syn.ReviewedTo = reviewedTo
			resp["llm_synthesis"] = syn
			resp["llm_source"] = "llm:" + b.provider
		}
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(resp)
}

// ---- relevance gate (search results) -----------------------------------------
//
// The clinical-trials CLI matches by broad FTS full-text search with no
// condition filter, so a "diabetes" search can return Preterm Birth or
// Parkinson trials. This web-side gate partitions result.results[] into
// on-topic and off-topic BEFORE display and BEFORE the LLM prompt. It is
// deliberately conservative: any parse doubt keeps the trial (or passes the
// whole JSON through unchanged), and nothing is silently lost — dropped trials
// move to result.filtered_out with result.filtered_count alongside.

// relevanceGatedCmds names the commands whose output goes through the gate.
// Only search: digest's JSON is {term,total,recruiting,newest[],…} with no
// results[]/conditions[] to judge (verified in cli-src/internal/cli/digest.go).
var relevanceGatedCmds = map[string]bool{"search": true}

// relevanceCmds names the commands whose AI answer carries per-trial relevance
// labels (trial_relevance) and that accept "Review next" passes
// (review_offset). Both return a trial list for a free-text query, so a label
// per trial makes sense; live 2026-11-26 a recruiting "long covid" list held
// healthy-volunteer, allopurinol and dysphagia-registry trials. This is NOT the
// keyword gate above, which stays search-only.
var relevanceCmds = map[string]bool{"search": true, "recruiting": true}

// gateStopwords are English filler words dropped from the query before
// matching. Most are under the 3-char length floor anyway; listed in full so
// the rule reads explicitly.
var gateStopwords = map[string]struct{}{
	"in": {}, "of": {}, "the": {}, "and": {}, "for": {}, "with": {},
	"to": {}, "on": {}, "a": {}, "an": {}, "or": {}, "vs": {},
}

// foldAccents maps accented Latin letters to their base letter so "sclérose"
// matches "sclerose". Dependency-free (no x/text): Latin-1 Supplement plus the
// Hungarian long vowels from Latin Extended-A. Unlisted runes pass through.
var foldAccents = map[rune]rune{
	'à': 'a', 'á': 'a', 'â': 'a', 'ã': 'a', 'ä': 'a', 'å': 'a',
	'è': 'e', 'é': 'e', 'ê': 'e', 'ë': 'e',
	'ì': 'i', 'í': 'i', 'î': 'i', 'ï': 'i',
	'ò': 'o', 'ó': 'o', 'ô': 'o', 'õ': 'o', 'ö': 'o', 'ő': 'o',
	'ù': 'u', 'ú': 'u', 'û': 'u', 'ü': 'u', 'ű': 'u',
	'ç': 'c', 'ñ': 'n', 'ý': 'y', 'ÿ': 'y',
}

// normalizeGateText lowercases and folds accents; applied identically to the
// query tokens and to every trial haystack so both sides compare in the same
// alphabet.
func normalizeGateText(s string) string {
	s = strings.ToLower(s)
	return strings.Map(func(r rune) rune {
		if b, ok := foldAccents[r]; ok {
			return b
		}
		return r
	}, s)
}

// contentTokens tokenizes the user's query for the relevance gate: lowercase,
// accents folded, split on non-alphanumeric runes, then tokens shorter than 3
// chars and stopwords dropped. An empty return DISABLES the gate — an empty or
// too-short query must never filter anything.
func contentTokens(query string) []string {
	fields := strings.FieldsFunc(normalizeGateText(query), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		if len(f) < 3 {
			continue
		}
		if _, stop := gateStopwords[f]; stop {
			continue
		}
		out = append(out, f)
	}
	return out
}

// trialRelevant reports whether ANY content token appears (case-insensitive,
// accent-folded substring) in ANY of the trial's conditions[], title, or
// interventions[]. A trial whose shape can't be parsed is kept — the gate must
// never drop what it can't judge.
func trialRelevant(entry json.RawMessage, tokens []string) bool {
	var t struct {
		ID            string   `json:"id"`
		Title         string   `json:"title"`
		Conditions    []string `json:"conditions"`
		Interventions []string `json:"interventions"`
	}
	if err := json.Unmarshal(entry, &t); err != nil {
		return true
	}
	parts := make([]string, 0, 2+len(t.Conditions)+len(t.Interventions))
	parts = append(parts, t.ID, t.Title)
	parts = append(parts, t.Conditions...)
	parts = append(parts, t.Interventions...)
	hay := normalizeGateText(strings.Join(parts, "\n"))
	for _, tok := range tokens {
		if strings.Contains(hay, tok) {
			return true
		}
	}
	return false
}

// relevanceGate applies the gate to one search response. Kept trials are
// passed through byte-identical (json.RawMessage, never re-marshaled
// individually); dropped trials move to filtered_out. On ANY doubt — no
// content tokens, unparseable JSON, missing/odd results shape, marshal
// failure — the input is returned unchanged. When nothing is dropped the
// input is returned byte-identical (no filtered_out/filtered_count added).
func relevanceGate(raw []byte, query string) []byte {
	tokens := contentTokens(query)
	if len(tokens) == 0 {
		return raw
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return raw
	}
	rawList, ok := obj["results"]
	if !ok {
		return raw
	}
	var list []json.RawMessage
	if err := json.Unmarshal(rawList, &list); err != nil {
		return raw
	}
	kept := make([]json.RawMessage, 0, len(list))
	dropped := make([]json.RawMessage, 0)
	for _, entry := range list {
		if trialRelevant(entry, tokens) {
			kept = append(kept, entry)
		} else {
			dropped = append(dropped, entry)
		}
	}
	if len(dropped) == 0 {
		return raw
	}
	keptJSON, err := json.Marshal(kept)
	if err != nil {
		return raw
	}
	droppedJSON, err := json.Marshal(dropped)
	if err != nil {
		return raw
	}
	countJSON, err := json.Marshal(len(dropped))
	if err != nil {
		return raw
	}
	obj["results"] = keptJSON
	obj["filtered_out"] = droppedJSON
	obj["filtered_count"] = countJSON
	out, err := json.Marshal(obj)
	if err != nil {
		return raw
	}
	return out
}

// stripFilteredOut removes the gate's rejects from a result so the LLM never
// reads them. The browser must keep filtered_out (filteredNote renders it, so
// nothing is hidden silently), but the model must not: a diabetes search whose
// synthesis cited NCT05147701 (eye disease) and NCT00956293 (renal
// transplantation) drew a conclusion from trials the reader could not see,
// both of them in filtered_out. Same pass-through discipline as the gate — any
// error returns the input untouched, because a search must never fail here.
func stripFilteredOut(raw []byte) []byte {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return raw
	}
	_, hasOut := obj["filtered_out"]
	_, hasCount := obj["filtered_count"]
	if !hasOut && !hasCount {
		return raw
	}
	delete(obj, "filtered_out")
	delete(obj, "filtered_count")
	out, err := json.Marshal(obj)
	if err != nil {
		return raw
	}
	return out
}

// ---- aggregate normalization (phase_distribution) ------------------------------
//
// The CLI's buildTrialListView (cli-src/internal/cli/recruiting.go) counts one
// distribution entry PER PHASE VALUE: a trial whose registry record has no
// phases contributes nothing, and a Phase 1/Phase 2 trial is counted twice.
// Observed live: recruiting "heart disease" returned 10 trials but the
// phase_distribution summed to 5 — the 5 phaseless trials silently vanished
// from the breakdown. The vendored CLI is generated code, so the fix lives
// here: whenever a result carries BOTH a phase_distribution and a trial list,
// the distribution is rebuilt one-label-per-trial ("Not specified" when the
// trial has no phases; multi-phase trials get a joined "Phase 1/Phase 2"
// label), which makes the counts sum to exactly the number of trials shown.

// webPhaseLabel mirrors the CLI's phaseLabel mapping (cli-src intel.go) so the
// rebuilt labels match what the CLI would print for a present phase.
func webPhaseLabel(phase string) string {
	switch phase {
	case "EARLY_PHASE1":
		return "Early Phase 1"
	case "PHASE1":
		return "Phase 1"
	case "PHASE2":
		return "Phase 2"
	case "PHASE3":
		return "Phase 3"
	case "PHASE4":
		return "Phase 4"
	case "NA", "":
		return "N/A"
	default:
		return phase
	}
}

// notSpecifiedLabel is the bucket for trials whose registry record carries no
// phase information at all (distinct from an explicit "NA" phase).
const notSpecifiedLabel = "Not specified"

// rankedEntry matches the CLI's {label,count} distribution entry shape.
type rankedEntry struct {
	Label string `json:"label"`
	Count int    `json:"count"`
}

// trialListKeys are the result keys that may hold the trial list a
// phase_distribution was computed from.
var trialListKeys = []string{"trials", "results"}

// trialListKeysFilled are the Trial list fields the CLI tags omitempty. A JSON
// export of 126 live rows had 14 without "countries" and one without
// "interventions"; a missing list key is filled with []. Dates and why_stopped
// are deliberately not filled: there an absent key means "not posted".
var trialListKeysFilled = []string{"conditions", "interventions", "countries", "secondary_ids"}

// missingTrialListKeys returns the trialListKeysFilled keys a Trial row lacks,
// to be filled with []. A Trial row is recognised by its "phases" key, which
// the CLI always emits; any other row shape gets none.
func missingTrialListKeys(trial map[string]json.RawMessage) []string {
	if _, ok := trial["phases"]; !ok {
		return nil
	}
	var missing []string
	for _, k := range trialListKeysFilled {
		if _, has := trial[k]; !has {
			missing = append(missing, k)
		}
	}
	return missing
}

// appendObjectFields splices the "key":value pairs in fields into the JSON
// object item just before its closing brace, so the existing key order (which
// the web table takes its columns from) is kept; re-encoding through a map
// would sort the keys. Tolerates whitespace before the brace and the empty
// object. Reports false when item does not end in "}" or the result is invalid.
func appendObjectFields(item json.RawMessage, fields []string) (json.RawMessage, bool) {
	const ws = " \t\r\n"
	trimmed := bytes.TrimRight(item, ws)
	if len(trimmed) == 0 || trimmed[len(trimmed)-1] != '}' {
		return nil, false
	}
	body := bytes.TrimRight(trimmed[:len(trimmed)-1], ws)
	var b bytes.Buffer
	b.Write(body)
	if len(body) > 0 && body[len(body)-1] != '{' {
		b.WriteByte(',')
	}
	b.WriteString(strings.Join(fields, ","))
	b.WriteByte('}')
	if !json.Valid(b.Bytes()) {
		return nil, false
	}
	return b.Bytes(), true
}

// fillTrialRows applies the per-row fill to every object of the JSON array
// list: a missing "phase" becomes "" and a Trial row's missing list keys become
// [] (missingTrialListKeys). Rows are spliced, never re-encoded, so key order is
// kept. Reports whether any row changed.
func fillTrialRows(list []json.RawMessage) bool {
	changed := false
	for i, item := range list {
		var trial map[string]json.RawMessage
		if err := json.Unmarshal(item, &trial); err != nil {
			continue
		}
		var fields []string
		if _, has := trial["phase"]; !has {
			fields = append(fields, `"phase":""`)
		}
		for _, k := range missingTrialListKeys(trial) {
			fields = append(fields, `"`+k+`":[]`)
		}
		if len(fields) > 0 {
			b, ok := appendObjectFields(item, fields)
			if !ok {
				continue
			}
			list[i] = b
			changed = true
		}
	}
	return changed
}

// normalizeTrialPhase ensures every object in the "results" (or "rows") array
// of raw carries a "phase" key, and every Trial row its list keys
// (missingTrialListKeys). The same fill is applied to "filtered_out", the rows
// the relevance gate dropped, so one response follows one rule. The CLI omits
// the key when the field is empty (omitempty); callers in Python/R get a
// KeyError on those rows. Best-effort: any parse failure returns raw unchanged.
func normalizeTrialPhase(raw []byte) []byte {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return raw
	}
	key := ""
	for _, k := range trialListKeys {
		if _, ok := obj[k]; ok {
			key = k
			break
		}
	}
	if key == "" {
		if _, ok := obj["rows"]; ok {
			key = "rows"
		}
	}
	if key == "" {
		return raw
	}
	var list []json.RawMessage
	if err := json.Unmarshal(obj[key], &list); err != nil {
		return raw
	}
	changed := fillTrialRows(list)
	var filtered []json.RawMessage
	if fo, ok := obj["filtered_out"]; ok && json.Unmarshal(fo, &filtered) == nil {
		if fillTrialRows(filtered) {
			newFiltered, err := json.Marshal(filtered)
			if err != nil {
				return raw
			}
			obj["filtered_out"] = newFiltered
			changed = true
		}
	}
	if !changed {
		return raw
	}
	newList, err := json.Marshal(list)
	if err != nil {
		return raw
	}
	obj[key] = newList
	out, err := json.Marshal(obj)
	if err != nil {
		return raw
	}
	return out
}

// normalizePhaseDistribution rebuilds obj.phase_distribution from the trial
// list (top level and compare's drug_a/drug_b sub-objects). On ANY doubt —
// no phase_distribution key, no trial list, unparseable JSON — the input is
// returned unchanged, and when nothing changes the bytes pass through
// untouched.
func normalizePhaseDistribution(raw []byte) []byte {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return raw
	}
	changed := normalizePhaseObject(obj)
	for _, k := range []string{"drug_a", "drug_b"} {
		sub, ok := obj[k]
		if !ok {
			continue
		}
		var subObj map[string]json.RawMessage
		if err := json.Unmarshal(sub, &subObj); err != nil {
			continue
		}
		if normalizePhaseObject(subObj) {
			if enc, err := json.Marshal(subObj); err == nil {
				obj[k] = enc
				changed = true
			}
		}
	}
	if !changed {
		return raw
	}
	out, err := json.Marshal(obj)
	if err != nil {
		return raw
	}
	return out
}

// normalizePhaseObject rebuilds phase_distribution inside one object in place.
// Returns true when the distribution was replaced.
func normalizePhaseObject(obj map[string]json.RawMessage) bool {
	if _, ok := obj["phase_distribution"]; !ok {
		return false
	}
	var list []struct {
		Phases []string `json:"phases"`
	}
	found := false
	for _, k := range trialListKeys {
		rawList, ok := obj[k]
		if !ok {
			continue
		}
		if err := json.Unmarshal(rawList, &list); err == nil {
			found = true
			break
		}
	}
	if !found {
		return false
	}
	counts := map[string]int{}
	order := make([]string, 0, 8)
	for _, t := range list {
		label := notSpecifiedLabel
		if len(t.Phases) > 0 {
			labels := make([]string, 0, len(t.Phases))
			for _, p := range t.Phases {
				labels = append(labels, webPhaseLabel(p))
			}
			label = strings.Join(labels, "/")
		}
		if counts[label] == 0 {
			order = append(order, label)
		}
		counts[label]++
	}
	entries := make([]rankedEntry, 0, len(order))
	for _, l := range order {
		entries = append(entries, rankedEntry{Label: l, Count: counts[l]})
	}
	// stable insertion sort by count desc (ties keep first-seen order); the
	// list is tiny and main.go deliberately avoids importing sort.
	for i := 1; i < len(entries); i++ {
		for j := i; j > 0 && entries[j-1].Count < entries[j].Count; j-- {
			entries[j-1], entries[j] = entries[j], entries[j-1]
		}
	}
	enc, err := json.Marshal(entries)
	if err != nil {
		return false
	}
	obj["phase_distribution"] = enc
	return true
}

// buildChildEnv returns the environment for the child CLI process: the
// server's own environment with EVERY provider key removed. The child is
// always keyless — BYOK keys are used only for the in-process LLM call and
// must never reach a subprocess.
func buildChildEnv() []string {
	strip := make(map[string]struct{}, len(allProviderEnvVars))
	for _, v := range allProviderEnvVars {
		strip[v] = struct{}{}
	}
	base := os.Environ()
	out := make([]string, 0, len(base))
	for _, kv := range base {
		name := kv
		if i := strings.IndexByte(kv, '='); i >= 0 {
			name = kv[:i]
		}
		if _, drop := strip[name]; drop {
			continue // never inherit the server's own provider keys
		}
		out = append(out, kv)
	}
	return out
}

// quoteToken quotes a short untrusted token for safe inclusion in an error
// message, stripping control bytes so it can't echo terminal escapes.
func quoteToken(s string) string {
	if len(s) > 40 {
		s = s[:40]
	}
	return "\"" + strings.Map(func(r rune) rune {
		if r < 0x20 {
			return '?'
		}
		return r
	}, s) + "\""
}

func redact(s, key string) string {
	if key == "" {
		return s
	}
	return strings.ReplaceAll(s, key, "[REDACTED]")
}

func sortedKeys(m map[string]cmdSpec) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	// simple insertion sort (small maps) to avoid importing sort for one use
	for i := 1; i < len(keys); i++ {
		for j := i; j > 0 && keys[j-1] > keys[j]; j-- {
			keys[j-1], keys[j] = keys[j], keys[j-1]
		}
	}
	return keys
}

func writeError(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}
