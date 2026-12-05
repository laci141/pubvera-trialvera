package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The /mcp endpoint lets Claude (claude.ai, the desktop app, the mobile apps)
// call five of the registry lookups the web page offers, as MCP tools. Same
// design as pubvera-retractis' mcp.go.
//
// Tools (all read-only: they only read ClinicalTrials.gov through the child
// CLI and change nothing anywhere):
//
//   - search_trials {query, limit}: `search <query> --json --limit <N>`, the
//     CLI's full-text search (query.term). Rows are decoded (decodeEntities),
//     phase-filled (normalizeTrialPhase) and flattened to 14 keys in
//     {notice, status, returned, requested, truncated, results}. limit:
//     default 25, max 100. relevanceGate is NOT applied: the model judges
//     relevance from each row's conditions.
//   - recruiting_trials {condition, limit}: `recruiting <condition> --json
//     --limit <N>`, the registry's condition field (query.cond) with the
//     server-side filter RECRUITING (only RECRUITING: not NOT_YET_RECRUITING
//     or ENROLLING_BY_INVITATION). Same 14-key rows in {notice, status,
//     total_matching, returned, requested, truncated, results}; total_matching
//     is the registry's real count. The CLI's phase_distribution and
//     top_countries are computed from the returned rows only, so they are not
//     passed on. limit: default 25, max 100.
//   - trial_risk {nct_id}: `risk <ID> --json`.
//   - trial_timeline {nct_id}: `timeline <ID> --json`.
//   - similar_trials {nct_id, limit}: `similar <ID> --json --limit <N>`;
//     limit default 10, max 50.
//
// The three NCT-id tools return {notice, status, data}: status ok, or
// not_found when the CLI exits 3 (HTTP 404 for a well-formed unknown id).
//
// Every run goes through mcpRunCLI, not runCLI (the web path stays as it is):
// one MCP slot, then one of the shared CLI slots (cliSem), the requestBudget
// deadline and buildChildEnv. stderr is never logged or returned: the log line
// carries only cmd, elapsed_ms, bytes and err=exec.
//
// Cost (measured on the live server, 2026-12-03):
//
//   - search: 25 rows 22639 bytes, 100 rows 88314, 200 rows 176677 (about
//     680 bytes a row), so 100 rows can exceed mcpResultBudget.
//   - recruiting (pin ed2dc46): 25 rows 22520 bytes in 0.66 s, 100 rows
//     91018 bytes in 0.22 s; COPD total_matching 455. No match: stdout has
//     total_matching 0, trials [] and a note, stderr says "no results", exit
//     code 3, which recruiting_trials turns into status none.
//   - risk 851 bytes, timeline 451 bytes, similar 9373 bytes for 25 matches.
//   - A query starting with '-' was read as a flag: `--help` printed the help
//     and exited 0. NCT00000000 gave HTTP 400 "incorrect format", exit 5.
//
// Why one slot and no token bucket: with mcpSlots = 1, /mcp has at most one
// ClinicalTrials.gov run in flight, and a call takes about 0.2 to 1.0 s, so
// back-to-back calls stay near one to five requests a second. Cloudflare
// already limits each IP to 20 requests per 10 s. The ClinicalTrials.gov rate
// limit was NOT measured; a token bucket would add a dependency and a second
// limit tuned to a number nobody measured, so there is none.
//
// Byte budget: a result is at most mcpResultBudget bytes, notice included.
// search_trials and recruiting_trials drop rows from the end until it fits
// and say so in the notice (⚠️ RESULTS CUT) and in truncated. The search CLI
// gives no total count, so its envelope carries none; recruiting's does.
//
// Transport choices, all set in newMCPHandler:
//
//   - Stateless: no Mcp-Session-Id, no per-client state kept in memory.
//   - JSONResponse: answers are application/json, not an event stream.
//   - MaxRequestBodyBytes: 64 KiB; a call is a few hundred bytes.
//
// Access control is NOT in this file (Caddy, see pubvera-infra). What this
// file adds, in the order a call meets them: input validation, one MCP run at
// a time (mcpSem), the shared CLI slots, a byte budget per result, and
// cross-origin protection against browser requests.

// mcpSlots is how many MCP tool calls may run at once. One: see above.
const mcpSlots = 1

// mcpSem is the MCP slot. A call that finds it taken waits up to mcpSlotWait
// (a judgement, like cliSlotWait; a var so tests can shorten it) and then
// fails as busy.
var (
	mcpSem      = make(chan struct{}, mcpSlots)
	mcpSlotWait = 3 * time.Second
)

// Row limits. 0 or absent means the default.
const (
	mcpSearchDefaultLimit  = 25
	mcpSearchMaxLimit      = 100
	mcpSimilarDefaultLimit = 10
	mcpSimilarMaxLimit     = 50

	mcpRecruitingDefaultLimit = 25
	mcpRecruitingMaxLimit     = 100
)

// mcpResultBudget caps the bytes of one tool result: the whole marshalled
// envelope, notice included.
const mcpResultBudget = 80000

// mcpMaxRunes is the longest query a tool accepts.
const mcpMaxRunes = 200

// mcpNCTRe is the NCT id shape, checked after trimming; the id is then
// upper-cased.
var mcpNCTRe = regexp.MustCompile(`^[Nn][Cc][Tt][0-9]{8}$`)

// The notice prefixes: the info and warning emoji, each followed by a space.
const (
	mcpInfo = "ℹ️ "
	mcpWarn = "⚠️ "
)

// The fixed notices. Every successful result starts with one of them.
const (
	mcpNoticeNone     = mcpInfo + "NO RECORDS - no trial matched this query. Try fewer or different words. Absence of results is not evidence that no trial exists."
	mcpNoticeOK       = mcpInfo + "REGISTRY MATCHES - ClinicalTrials.gov records found by full-text search. The match is broad: check each trial's conditions before relying on it."
	mcpNoticePartial  = mcpInfo + "PARTIAL LIST - the requested number of trials was returned; more matching trials may exist and the total is not known. The match is broad: check each trial's conditions before relying on it."
	mcpNoticeCut      = mcpWarn + "RESULTS CUT - the list was shortened to fit the size limit. Tell the user the list is incomplete."
	mcpNoticeRisk     = mcpInfo + "HEURISTIC SCORE - score and level are computed by Trialvera's registry CLI from public registry fields; they are not a ClinicalTrials.gov field and not a judgement of the trial's quality or safety. Tell the user this."
	mcpNoticeTimeline = mcpInfo + "REGISTRY DATES - these are the dates the registry posts for this trial; an event with no posted date is omitted."
	mcpNoticeSimilar  = mcpInfo + "SIMILAR TRIALS - related trials chosen by a simple registry-field score (see match_basis), not equivalent trials."
	mcpNoticeNotFound = mcpInfo + "NOT FOUND - ClinicalTrials.gov has no record for this NCT number. This does not mean the trial does not exist elsewhere."

	mcpNoticeRecruitingNone    = mcpInfo + "NO RECORDS - no RECRUITING trial matched this condition. Try a broader or different condition term. This is not proof that no trial exists: trials not yet recruiting or enrolling by invitation are not included."
	mcpNoticeRecruitingPartial = mcpInfo + "PARTIAL LIST - total_matching is the registry's count of RECRUITING trials whose condition matches; more exist than were returned. Tell the user the list is partial and how many match in total."
	mcpNoticeRecruitingAll     = mcpInfo + "ALL LISTED - every RECRUITING trial whose condition matches is listed. Status RECRUITING only: trials not yet recruiting or enrolling by invitation are not included."
)

// mcpInstructions is sent to the client at initialize.
const mcpInstructions = "Trialvera reads ClinicalTrials.gov registry records: full-text trial search, recruiting trials of a condition with the registry's total count, a heuristic risk score, a registry timeline and similar trials for an NCT number. " +
	"Every tool result starts with a notice field: read the notice field first and follow it. " +
	"Results are registry data, not medical advice. " +
	"Absence of records is not evidence that no trial exists. " +
	"An error \"server busy, retry shortly\" means wait a few seconds before calling again."

// mcpBusyRule ends every tool description.
const mcpBusyRule = "An error \"server busy, retry shortly\" means wait a few seconds and call again."

const (
	mcpSearchDescription = "Search ClinicalTrials.gov trials by free text. " +
		"This is the registry's full-text search (its query.term): the match is broad, there is no condition filter, and the registry gives no total count. " +
		"Returns up to 100 flat rows in the registry's order (id, title, status, phase, conditions, interventions, sponsor, enrollment, start_date, primary_completion_date, completion_date, countries, has_results, last_update) with notice, status, returned, requested and truncated. " +
		"limit: default 25, max 100 a call. Check each trial's conditions before relying on it. " +
		"For recruiting trials of a condition use recruiting_trials. " +
		"Read the \"notice\" field first: if it says PARTIAL LIST or RESULTS CUT, the user must be told the list is partial. " +
		mcpBusyRule
	mcpRecruitingDescription = "Trials that are recruiting now for a condition or disease. " +
		"Searches the registry's condition field (its query.cond), not free text, and keeps only trials whose overall status is RECRUITING (not NOT_YET_RECRUITING or ENROLLING_BY_INVITATION). " +
		"total_matching is the registry's real count of such trials; returned is how many rows this call carries. " +
		"Returns flat rows in the registry's order, with the same keys as search_trials, plus notice, status, total_matching, returned, requested and truncated. " +
		"limit: default 25, max 100 a call. " +
		"Read the \"notice\" field first: if it says PARTIAL LIST or RESULTS CUT, the user must be told the list is partial. " +
		mcpBusyRule
	mcpRiskDescription = "Heuristic risk score for one trial, by NCT number. " +
		"An explainable 0-100 score computed by Trialvera's registry CLI from five signals: status and termination history, posted enrollment, geographic breadth, sponsor track record, and trial phase; each factor's points are returned. " +
		"Returns notice, status (ok or not_found) and data (id, title, status, sponsor, sponsor_trials, score, level, factors). " +
		"Not a ClinicalTrials.gov field and not a judgement of quality or safety. " +
		mcpBusyRule
	mcpTimelineDescription = "Registry timeline of one trial, by NCT number: the posted start, primary completion, completion and last-update dates, in date order; an event with no posted date is omitted. " +
		"Returns notice, status (ok or not_found) and data (id, title, status, events). " +
		mcpBusyRule
	mcpSimilarDescription = "Trials similar to one trial, by NCT number. " +
		"Candidates are trials on the seed's primary condition, scored +2 per shared phase, +1 per additional shared condition and +1 per shared intervention word; registry fields only, no ML. " +
		"Returns notice, status (ok or not_found) and data (seed_id, seed_title, match_basis, total_found, matches). " +
		"total_found is the number of matches returned after the limit, not a total. " +
		"limit: default 10, max 50. " +
		mcpBusyRule
)

// Tool inputs. The jsonschema tags become the field descriptions Claude
// reads; a field without omitempty is required in the generated schema.

type mcpSearchInput struct {
	Query string `json:"query" jsonschema:"free text to search ClinicalTrials.gov for, for example asthma biologics; 1 to 200 characters, not starting with '-'"`
	Limit int    `json:"limit,omitempty" jsonschema:"rows to return, 1 to 100, default 25"`
}

type mcpRecruitingInput struct {
	Condition string `json:"condition" jsonschema:"a condition or disease, for example COPD; matched against the registry's condition field; 1 to 200 characters, not starting with '-'"`
	Limit     int    `json:"limit,omitempty" jsonschema:"rows to return, 1 to 100, default 25"`
}

type mcpIDInput struct {
	NCTID string `json:"nct_id" jsonschema:"a ClinicalTrials.gov NCT number such as NCT01234567"`
}

type mcpSimilarInput struct {
	NCTID string `json:"nct_id" jsonschema:"a ClinicalTrials.gov NCT number such as NCT01234567"`
	Limit int    `json:"limit,omitempty" jsonschema:"similar trials to return, 1 to 50, default 10"`
}

// readOnlyTool marks a tool as reading only. OpenWorldHint is true: the tools
// reach ClinicalTrials.gov. DestructiveHint is set to false explicitly,
// because MCP reads a missing destructiveHint as true.
func readOnlyTool(name, title, description string) *mcp.Tool {
	openWorld, destructive := true, false
	return &mcp.Tool{
		Name:        name,
		Title:       title,
		Description: description,
		Annotations: &mcp.ToolAnnotations{
			Title:           title,
			ReadOnlyHint:    true,
			IdempotentHint:  true,
			DestructiveHint: &destructive,
			OpenWorldHint:   &openWorld,
		},
	}
}

// newMCPServer builds the MCP server with its five tools. One server serves
// every request: the handler is stateless and the tools keep no state.
func newMCPServer() *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{
		Name:    "trialvera",
		Title:   "Trialvera",
		Version: appVersion,
	}, &mcp.ServerOptions{Instructions: mcpInstructions})

	mcp.AddTool(s, readOnlyTool("search_trials", "Search ClinicalTrials.gov trials", mcpSearchDescription), mcpSearch)
	mcp.AddTool(s, readOnlyTool("trial_risk", "Heuristic trial risk score", mcpRiskDescription), mcpRisk)
	mcp.AddTool(s, readOnlyTool("trial_timeline", "Registry timeline of a trial", mcpTimelineDescription), mcpTimeline)
	mcp.AddTool(s, readOnlyTool("similar_trials", "Trials similar to a trial", mcpSimilarDescription), mcpSimilar)
	mcp.AddTool(s, readOnlyTool("recruiting_trials", "Recruiting trials for a condition", mcpRecruitingDescription), mcpRecruiting)
	return s
}

// newMCPHandler returns the HTTP handler for /mcp.
//
// The cross-origin wrapper refuses POSTs that a browser marks as coming from
// another site (Sec-Fetch-Site / Origin), so a web page cannot use a visitor's
// browser to call /mcp. Server-to-server calls, which is what Claude makes,
// carry neither header and pass.
func newMCPHandler() http.Handler {
	s := newMCPServer()
	h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return s }, &mcp.StreamableHTTPOptions{
		Stateless:                    true,
		JSONResponse:                 true,
		MaxRequestBodyBytes:          64 << 10,
		PropagateRequestCancellation: true,
	})
	return http.NewCrossOriginProtection().Handler(h)
}

// mcpTextArg trims a text argument and checks it. A leading '-' would be read
// as a flag by the CLI's flag parser (measured: --help printed the help), so
// it is refused here.
func mcpTextArg(field, v string) (string, error) {
	v = strings.TrimSpace(v)
	bad := v == ""
	if utf8.RuneCountInString(v) > mcpMaxRunes {
		bad = true
	}
	if strings.HasPrefix(v, "-") {
		bad = true
	}
	if bad {
		return "", fmt.Errorf("%s must be 1 to %d characters and must not start with '-'", field, mcpMaxRunes)
	}
	return v, nil
}

// mcpNCTArg trims and checks an NCT id and returns it upper-cased.
func mcpNCTArg(v string) (string, error) {
	v = strings.TrimSpace(v)
	if !mcpNCTRe.MatchString(v) {
		return "", errors.New("nct_id must look like NCT01234567")
	}
	return strings.ToUpper(v), nil
}

// mcpLimitArg turns a tool's limit into the --limit it sends.
func mcpLimitArg(limit, def, max int) (int, error) {
	if limit == 0 {
		return def, nil
	}
	if limit < 0 || limit > max {
		return 0, fmt.Errorf("limit must be between 1 and %d", max)
	}
	return limit, nil
}

// Tool error messages. Nothing the CLI prints on stderr is ever passed on.
var (
	errMCPBusy       = errors.New("server busy, retry shortly")
	errMCPStopped    = errors.New("request stopped, try again")
	errMCPUpstream   = errors.New("upstream data source failed, try again later")
	errMCPUnexpected = errors.New("unexpected data")
	errMCPTooLarge   = errors.New("result too large")
	// errMCPNotFound is exit code 3, HTTP 404 for a well-formed unknown NCT id.
	// The NCT-id tools turn it into status not_found.
	errMCPNotFound = errors.New("not found")
)

// mcpAcquire takes the MCP slot, waiting up to mcpSlotWait for it.
func mcpAcquire(ctx context.Context) error {
	select {
	case mcpSem <- struct{}{}:
		return nil
	default:
	}
	t := time.NewTimer(mcpSlotWait)
	defer t.Stop()
	select {
	case mcpSem <- struct{}{}:
		return nil
	case <-t.C:
		return errMCPBusy
	case <-ctx.Done():
		return errMCPStopped
	}
}

func mcpRelease() { <-mcpSem }

// mcpRunCLI runs the CLI for one tool call and returns its trimmed stdout. It
// takes the MCP slot, then one of the shared CLI slots, so /mcp never holds
// more than one of them. The returned error is always one of the errMCP*
// values above. stderr is discarded: it is never logged or returned.
func mcpRunCLI(ctx context.Context, args ...string) ([]byte, error) {
	cmd := args[0]
	if err := mcpAcquire(ctx); err != nil {
		log.Printf("mcp: busy cmd=%s", cmd)
		return nil, err
	}
	defer mcpRelease()
	if err := cliSem.acquire(ctx); err != nil {
		log.Printf("mcp: busy cmd=%s", cmd)
		if errors.Is(err, errCLIBusy) {
			return nil, errMCPBusy
		}
		return nil, errMCPStopped
	}
	defer cliSem.release()

	ctx, cancel := context.WithTimeout(ctx, requestBudget)
	defer cancel()

	// #nosec G204 -- a fixed subcommand plus validated user text as discrete
	// argv elements (no shell); the child env carries no provider key.
	c := exec.CommandContext(ctx, cliBinaryPath(), args...)
	c.Env = buildChildEnv()
	var stdout bytes.Buffer
	c.Stdout = &stdout
	c.Stderr = io.Discard

	start := time.Now()
	runErr := c.Run()
	elapsed := time.Since(start).Milliseconds()
	out := bytes.TrimSpace(stdout.Bytes())
	if runErr != nil {
		log.Printf("mcp: fail cmd=%s elapsed_ms=%d bytes=%d err=exec", cmd, elapsed, len(out))
		var ee *exec.ExitError
		switch {
		case ctx.Err() != nil:
			return nil, errMCPStopped
		case errors.As(runErr, &ee) && ee.ExitCode() == 3:
			return nil, errMCPNotFound
		default:
			return nil, errMCPUpstream
		}
	}
	log.Printf("mcp: ok cmd=%s elapsed_ms=%d bytes=%d", cmd, elapsed, len(out))
	return out, nil
}

// mcpText wraps a result text as the tool result.
func mcpText(text string) *mcp.CallToolResult {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}
}

// mcpMarshal writes v as compact JSON. The emoji stay UTF-8 characters, and
// SetEscapeHTML(false) keeps "&", "<" and ">" as they are.
func mcpMarshal(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// ------ trial_risk, trial_timeline, similar_trials ------

// mcpDataEnvelope is what the NCT-id tools return. The field order is the
// JSON key order, so "notice" is the first thing the model reads.
type mcpDataEnvelope struct {
	Notice string          `json:"notice"`
	Status string          `json:"status"`
	Data   json.RawMessage `json:"data"`
}

func mcpRisk(ctx context.Context, _ *mcp.CallToolRequest, in mcpIDInput) (*mcp.CallToolResult, any, error) {
	id, err := mcpNCTArg(in.NCTID)
	if err != nil {
		return nil, nil, err
	}
	return mcpDataTool(ctx, "trial_risk", mcpNoticeRisk, "risk", id, "--json")
}

func mcpTimeline(ctx context.Context, _ *mcp.CallToolRequest, in mcpIDInput) (*mcp.CallToolResult, any, error) {
	id, err := mcpNCTArg(in.NCTID)
	if err != nil {
		return nil, nil, err
	}
	return mcpDataTool(ctx, "trial_timeline", mcpNoticeTimeline, "timeline", id, "--json")
}

func mcpSimilar(ctx context.Context, _ *mcp.CallToolRequest, in mcpSimilarInput) (*mcp.CallToolResult, any, error) {
	id, err := mcpNCTArg(in.NCTID)
	if err != nil {
		return nil, nil, err
	}
	limit, err := mcpLimitArg(in.Limit, mcpSimilarDefaultLimit, mcpSimilarMaxLimit)
	if err != nil {
		return nil, nil, err
	}
	return mcpDataTool(ctx, "similar_trials", mcpNoticeSimilar, "similar", id, "--json", "--limit", strconv.Itoa(limit))
}

// mcpDataTool runs args and wraps the CLI JSON, entity-decoded and compacted,
// as data. Exit 3 is a normal not_found result with data null.
func mcpDataTool(ctx context.Context, tool, notice string, args ...string) (*mcp.CallToolResult, any, error) {
	out, err := mcpRunCLI(ctx, args...)
	var env mcpDataEnvelope
	switch {
	case errors.Is(err, errMCPNotFound):
		env = mcpDataEnvelope{Notice: mcpNoticeNotFound, Status: "not_found"}
	case err != nil:
		return nil, nil, err
	default:
		var data bytes.Buffer
		if err := json.Compact(&data, decodeEntities(out)); err != nil {
			log.Printf("mcp: unexpected data tool=%s bytes=%d", tool, len(out))
			return nil, nil, errMCPUnexpected
		}
		env = mcpDataEnvelope{Notice: notice, Status: "ok", Data: data.Bytes()}
	}
	b, err := mcpMarshal(env)
	if err != nil {
		return nil, nil, errMCPUnexpected
	}
	if len(b) > mcpResultBudget {
		log.Printf("mcp: too large tool=%s bytes=%d", tool, len(b))
		return nil, nil, errMCPTooLarge
	}
	return mcpText(string(b)), nil, nil
}

// ------ search_trials ------

// mcpSearchEnvelope is what search_trials returns, in this key order. The CLI
// gives no total count, so there is no total field.
type mcpSearchEnvelope struct {
	Notice    string        `json:"notice"`
	Status    string        `json:"status"`
	Returned  int           `json:"returned"`
	Requested int           `json:"requested"`
	Truncated bool          `json:"truncated"`
	Results   []mcpTrialRow `json:"results"`
}

// mcpTrialRow is one flat search row, in this key order. Phase stays raw:
// normalizeTrialPhase fills a missing phase with "", so it is never null.
type mcpTrialRow struct {
	ID                    string          `json:"id"`
	Title                 string          `json:"title"`
	Status                string          `json:"status"`
	Phase                 json.RawMessage `json:"phase"`
	Conditions            []string        `json:"conditions"`
	Interventions         []string        `json:"interventions"`
	Sponsor               string          `json:"sponsor"`
	Enrollment            int             `json:"enrollment"`
	StartDate             string          `json:"start_date"`
	PrimaryCompletionDate string          `json:"primary_completion_date"`
	CompletionDate        string          `json:"completion_date"`
	Countries             []string        `json:"countries"`
	HasResults            bool            `json:"has_results"`
	LastUpdate            string          `json:"last_update"`
}

func mcpSearch(ctx context.Context, _ *mcp.CallToolRequest, in mcpSearchInput) (*mcp.CallToolResult, any, error) {
	q, err := mcpTextArg("query", in.Query)
	if err != nil {
		return nil, nil, err
	}
	limit, err := mcpLimitArg(in.Limit, mcpSearchDefaultLimit, mcpSearchMaxLimit)
	if err != nil {
		return nil, nil, err
	}
	out, err := mcpRunCLI(ctx, "search", q, "--json", "--limit", strconv.Itoa(limit))
	if errors.Is(err, errMCPNotFound) {
		// Exit 3 is not a search answer; say so without passing anything on.
		return nil, nil, errMCPUnexpected
	}
	if err != nil {
		return nil, nil, err
	}
	text, err := mcpSearchText(out, limit)
	if err != nil {
		log.Printf("mcp: %v tool=search_trials bytes=%d", err, len(out))
		return nil, nil, err
	}
	return mcpText(text), nil, nil
}

// mcpSearchText turns the CLI's search JSON into the compact envelope text,
// cut to mcpResultBudget from the end.
func mcpSearchText(out []byte, requested int) (string, error) {
	norm := normalizeTrialPhase(decodeEntities(out))
	var doc struct {
		Results *[]mcpTrialRow `json:"results"`
	}
	if err := json.Unmarshal(norm, &doc); err != nil || doc.Results == nil {
		return "", errMCPUnexpected
	}
	rows := *doc.Results
	mcpFillRowLists(rows)
	env := mcpSearchEnvelope{Requested: requested}
	for k := len(rows); k >= 0; k-- {
		env.Results = rows[:k]
		env.Returned = k
		env.Truncated = k < len(rows)
		env.Status, env.Notice = mcpSearchNotice(env)
		b, err := mcpMarshal(env)
		if err != nil {
			return "", errMCPUnexpected
		}
		if len(b) <= mcpResultBudget {
			return string(b), nil
		}
	}
	return "", errMCPTooLarge
}

// mcpSearchNotice returns the status and the notice for an envelope whose
// counts are set.
func mcpSearchNotice(env mcpSearchEnvelope) (status, notice string) {
	switch {
	case env.Returned == 0 && !env.Truncated:
		return "none", mcpNoticeNone
	case env.Truncated:
		return "ok", mcpNoticeCut
	case env.Returned == env.Requested:
		return "ok", mcpNoticePartial
	default:
		return "ok", mcpNoticeOK
	}
}

// mcpFillRowLists turns nil list fields into [], so a row never has null.
func mcpFillRowLists(rows []mcpTrialRow) {
	for i := range rows {
		if rows[i].Conditions == nil {
			rows[i].Conditions = []string{}
		}
		if rows[i].Interventions == nil {
			rows[i].Interventions = []string{}
		}
		if rows[i].Countries == nil {
			rows[i].Countries = []string{}
		}
	}
}

// ------ recruiting_trials ------

// mcpRecruitingEnvelope is what recruiting_trials returns, in this key order.
// TotalMatching is the registry's count of RECRUITING trials for the
// condition, not a count of the rows returned.
type mcpRecruitingEnvelope struct {
	Notice        string        `json:"notice"`
	Status        string        `json:"status"`
	TotalMatching int           `json:"total_matching"`
	Returned      int           `json:"returned"`
	Requested     int           `json:"requested"`
	Truncated     bool          `json:"truncated"`
	Results       []mcpTrialRow `json:"results"`
}

func mcpRecruiting(ctx context.Context, _ *mcp.CallToolRequest, in mcpRecruitingInput) (*mcp.CallToolResult, any, error) {
	cond, err := mcpTextArg("condition", in.Condition)
	if err != nil {
		return nil, nil, err
	}
	limit, err := mcpLimitArg(in.Limit, mcpRecruitingDefaultLimit, mcpRecruitingMaxLimit)
	if err != nil {
		return nil, nil, err
	}
	out, err := mcpRunCLI(ctx, "recruiting", cond, "--json", "--limit", strconv.Itoa(limit))
	var text string
	switch {
	case errors.Is(err, errMCPNotFound):
		// Exit 3: no RECRUITING trial matched the condition. Neither the
		// CLI's stdout note nor its stderr is passed on.
		text, err = mcpRecruitingFit(0, []mcpTrialRow{}, limit)
	case err != nil:
		return nil, nil, err
	default:
		text, err = mcpRecruitingText(out, limit)
	}
	if err != nil {
		log.Printf("mcp: %v tool=recruiting_trials bytes=%d", err, len(out))
		return nil, nil, err
	}
	return mcpText(text), nil, nil
}

// mcpRecruitingText turns the CLI's recruiting JSON into the compact envelope
// text. Only total_matching and trials are read: phase_distribution and
// top_countries describe the returned rows only, and are dropped.
func mcpRecruitingText(out []byte, requested int) (string, error) {
	norm := normalizeTrialPhase(decodeEntities(out))
	var doc struct {
		TotalMatching *int           `json:"total_matching"`
		Trials        *[]mcpTrialRow `json:"trials"`
	}
	if err := json.Unmarshal(norm, &doc); err != nil || doc.TotalMatching == nil || doc.Trials == nil {
		return "", errMCPUnexpected
	}
	rows := *doc.Trials
	mcpFillRowLists(rows)
	return mcpRecruitingFit(*doc.TotalMatching, rows, requested)
}

// mcpRecruitingFit builds the envelope and drops rows from the end until the
// marshalled text fits mcpResultBudget.
func mcpRecruitingFit(total int, rows []mcpTrialRow, requested int) (string, error) {
	env := mcpRecruitingEnvelope{TotalMatching: total, Requested: requested}
	for k := len(rows); k >= 0; k-- {
		env.Results = rows[:k]
		env.Returned = k
		env.Truncated = k < len(rows)
		env.Status, env.Notice = mcpRecruitingNotice(env)
		b, err := mcpMarshal(env)
		if err != nil {
			return "", errMCPUnexpected
		}
		if len(b) <= mcpResultBudget {
			return string(b), nil
		}
	}
	return "", errMCPTooLarge
}

// mcpRecruitingNotice returns the status and the notice for an envelope whose
// counts are set. A cut wins over everything else.
func mcpRecruitingNotice(env mcpRecruitingEnvelope) (status, notice string) {
	switch {
	case env.Truncated:
		return "ok", mcpNoticeCut
	case env.Returned == 0 && env.TotalMatching == 0:
		return "none", mcpNoticeRecruitingNone
	case env.Returned < env.TotalMatching:
		return "ok", mcpNoticeRecruitingPartial
	default:
		return "ok", mcpNoticeRecruitingAll
	}
}
