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
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// These tests talk to /mcp with the official SDK's own CLIENT, through
// newMux, so they measure what a real MCP host sees: the route, the protocol,
// the tool list and the tool results.
//
// The child CLI is faked by a small Go program, compiled once (TestMain removes
// it), that CLI_BIN points at. Its behaviour comes from environment variables
// the test sets (buildChildEnv passes the environment on, minus provider keys):
//
//   - TRIALVERA_MCP_STUB_STDOUT: a file whose bytes it prints to stdout.
//   - TRIALVERA_MCP_STUB_STDERR: a line it prints to stderr.
//   - TRIALVERA_MCP_STUB_EXIT: its exit code.
//   - TRIALVERA_MCP_STUB_ARGV: a file it appends its argv to, one JSON array
//     per run, so a test can read the exact argv and count the runs.
//   - TRIALVERA_MCP_STUB_ENV: a file it writes its whole environment to.
//   - TRIALVERA_MCP_STUB_BLOCK_ON / _BLOCK_DIR: a run whose argv contains that
//     value creates <dir>/entered and waits until <dir>/release exists.
const mcpStubSrc = `package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func main() {
	if p := os.Getenv("TRIALVERA_MCP_STUB_ARGV"); p != "" {
		b, _ := json.Marshal(os.Args[1:])
		if f, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
			f.Write(append(b, '\n'))
			f.Close()
		}
	}
	if p := os.Getenv("TRIALVERA_MCP_STUB_ENV"); p != "" {
		os.WriteFile(p, []byte(strings.Join(os.Environ(), "\n")), 0o600)
	}
	if blk := os.Getenv("TRIALVERA_MCP_STUB_BLOCK_ON"); blk != "" {
		for _, a := range os.Args[1:] {
			if a != blk {
				continue
			}
			dir := os.Getenv("TRIALVERA_MCP_STUB_BLOCK_DIR")
			os.WriteFile(filepath.Join(dir, "entered"), nil, 0o600)
			deadline := time.Now().Add(30 * time.Second)
			for time.Now().Before(deadline) {
				if _, err := os.Stat(filepath.Join(dir, "release")); err == nil {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
		}
	}
	if p := os.Getenv("TRIALVERA_MCP_STUB_STDOUT"); p != "" {
		b, _ := os.ReadFile(p)
		os.Stdout.Write(b)
	}
	if s := os.Getenv("TRIALVERA_MCP_STUB_STDERR"); s != "" {
		fmt.Fprintln(os.Stderr, s)
	}
	code := 0
	fmt.Sscanf(os.Getenv("TRIALVERA_MCP_STUB_EXIT"), "%d", &code)
	os.Exit(code)
}
`

var (
	mcpStubOnce sync.Once
	mcpStubDir  string
	mcpStubBin  string
	mcpStubErr  error
)

// TestMain only removes the stub CLI that the MCP tests build once.
func TestMain(m *testing.M) {
	code := m.Run()
	if mcpStubDir != "" {
		os.RemoveAll(mcpStubDir)
	}
	os.Exit(code)
}

func buildMCPStubCLI(t *testing.T) string {
	t.Helper()
	mcpStubOnce.Do(func() {
		dir, err := os.MkdirTemp("", "trialvera-mcp-stub-")
		if err != nil {
			mcpStubErr = err
			return
		}
		mcpStubDir = dir
		if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte(mcpStubSrc), 0o600); err != nil {
			mcpStubErr = err
			return
		}
		if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module mcpstub\n\ngo 1.27\n"), 0o600); err != nil {
			mcpStubErr = err
			return
		}
		bin := filepath.Join(dir, "mcpstub")
		if runtime.GOOS == "windows" {
			bin += ".exe"
		}
		cmd := exec.Command("go", "build", "-o", bin, ".")
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			mcpStubErr = fmt.Errorf("%v\n%s", err, out)
			return
		}
		mcpStubBin = bin
	})
	if mcpStubErr != nil {
		t.Fatalf("build MCP stub CLI: %v", mcpStubErr)
	}
	return mcpStubBin
}

// mcpStub is one test's fake CLI: what it prints and where it records argv.
type mcpStub struct {
	argvPath string
	envPath  string
	blockDir string
}

// useMCPStub points CLI_BIN at the stub, which prints stdout, writes stderr
// and exits with code.
func useMCPStub(t *testing.T, stdout string, code int, stderr string) *mcpStub {
	t.Helper()
	bin := buildMCPStubCLI(t)
	dir := t.TempDir()
	outPath := filepath.Join(dir, "stdout")
	if err := os.WriteFile(outPath, []byte(stdout), 0o600); err != nil {
		t.Fatal(err)
	}
	s := &mcpStub{argvPath: filepath.Join(dir, "argv.log"), envPath: filepath.Join(dir, "env.txt"), blockDir: dir}
	t.Setenv("CLI_BIN", bin)
	t.Setenv("TRIALVERA_MCP_STUB_STDOUT", outPath)
	t.Setenv("TRIALVERA_MCP_STUB_STDERR", stderr)
	t.Setenv("TRIALVERA_MCP_STUB_EXIT", fmt.Sprint(code))
	t.Setenv("TRIALVERA_MCP_STUB_ARGV", s.argvPath)
	t.Setenv("TRIALVERA_MCP_STUB_ENV", s.envPath)
	t.Setenv("TRIALVERA_MCP_STUB_BLOCK_ON", "")
	t.Setenv("TRIALVERA_MCP_STUB_BLOCK_DIR", dir)
	return s
}

// calls returns the argv of every stub run so far.
func (s *mcpStub) calls(t *testing.T) [][]string {
	t.Helper()
	raw, err := os.ReadFile(s.argvPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var out [][]string
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if line == "" {
			continue
		}
		var argv []string
		if err := json.Unmarshal([]byte(line), &argv); err != nil {
			t.Fatalf("argv log line %q: %v", line, err)
		}
		out = append(out, argv)
	}
	return out
}

func (s *mcpStub) count(t *testing.T) int { t.Helper(); return len(s.calls(t)) }

func (s *mcpStub) lastArgv(t *testing.T) []string {
	t.Helper()
	c := s.calls(t)
	if len(c) == 0 {
		return nil
	}
	return c[len(c)-1]
}

// serveTest serves newMux on a test server.
func serveTest(t *testing.T) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(newMux())
	t.Cleanup(ts.Close)
	return ts
}

// connectMCP connects the SDK client to the /mcp route of ts. hc may be nil.
func connectMCPWith(t *testing.T, ts *httptest.Server, hc *http.Client) *mcp.ClientSession {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	client := mcp.NewClient(&mcp.Implementation{Name: "trialvera-test", Version: "1"}, nil)
	cs, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: ts.URL + "/mcp", HTTPClient: hc, MaxRetries: -1}, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs
}

func connectMCP(t *testing.T, ts *httptest.Server) *mcp.ClientSession {
	t.Helper()
	return connectMCPWith(t, ts, nil)
}

// callToolErr calls a tool and returns its single text content. It does not
// use t, so it can run in a goroutine.
func callToolErr(cs *mcp.ClientSession, name string, args map[string]any) (text string, isError bool, structured bool, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		return "", false, false, err
	}
	if len(res.Content) != 1 {
		return "", false, false, fmt.Errorf("%s: got %d content blocks, want 1", name, len(res.Content))
	}
	tc, ok := res.Content[0].(*mcp.TextContent)
	if !ok {
		return "", false, false, fmt.Errorf("%s: content is %T, want *mcp.TextContent", name, res.Content[0])
	}
	return tc.Text, res.IsError, res.StructuredContent != nil, nil
}

func callTool(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) (string, bool) {
	t.Helper()
	text, isErr, structured, err := callToolErr(cs, name, args)
	if err != nil {
		t.Fatalf("%s %.80v: %v", name, args, err)
	}
	if structured {
		t.Errorf("%s: structuredContent is set; the JSON must be sent once, as text", name)
	}
	return text, isErr
}

func callErr(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) string {
	t.Helper()
	text, isErr := callTool(t, cs, name, args)
	if !isErr {
		t.Fatalf("%s %.80v: isError is false, text %.300q", name, args, text)
	}
	return text
}

func callOK(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) string {
	t.Helper()
	text, isErr := callTool(t, cs, name, args)
	if isErr {
		t.Fatalf("%s %.80v: isError, text %.300q", name, args, text)
	}
	if !strings.HasPrefix(text, `{"notice":"`) {
		t.Errorf("%s: result does not start with the notice key: %.120q", name, text)
	}
	return text
}

// mcpLogBuf collects log output while a test runs. log.Logger serialises its
// writes; the mutex also covers the read.
type mcpLogBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *mcpLogBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *mcpLogBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func captureMCPLog(t *testing.T) *mcpLogBuf {
	t.Helper()
	b := &mcpLogBuf{}
	prev := log.Writer()
	log.SetOutput(b)
	t.Cleanup(func() { log.SetOutput(prev) })
	return b
}

// searchResult is the search_trials envelope.
type searchResult struct {
	Notice    string            `json:"notice"`
	Status    string            `json:"status"`
	Returned  int               `json:"returned"`
	Requested int               `json:"requested"`
	Truncated bool              `json:"truncated"`
	Results   []json.RawMessage `json:"results"`
}

func callSearch(t *testing.T, cs *mcp.ClientSession, args map[string]any) (searchResult, string) {
	t.Helper()
	text := callOK(t, cs, "search_trials", args)
	var res searchResult
	if err := json.Unmarshal([]byte(text), &res); err != nil {
		t.Fatalf("search_trials: result is not the JSON envelope: %v (%.300q)", err, text)
	}
	return res, text
}

// dataResult is the envelope of the three NCT-id tools.
type dataResult struct {
	Notice string          `json:"notice"`
	Status string          `json:"status"`
	Data   json.RawMessage `json:"data"`
}

func callData(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) (dataResult, string) {
	t.Helper()
	text := callOK(t, cs, name, args)
	var res dataResult
	if err := json.Unmarshal([]byte(text), &res); err != nil {
		t.Fatalf("%s: result is not the JSON envelope: %v (%.300q)", name, err, text)
	}
	return res, text
}

// The notices, written out here rather than taken from mcp.go so a change to
// either side fails a test. info and warn are the exact emoji bytes.
const (
	info = "\xe2\x84\xb9\xef\xb8\x8f "
	warn = "\xe2\x9a\xa0\xef\xb8\x8f "

	wantNoticeNone     = info + "NO RECORDS - no trial matched this query. A search with fewer or different words may find more. Absence of results is not evidence that no trial exists."
	wantNoticeOK       = info + "REGISTRY MATCHES - ClinicalTrials.gov records found by full-text search. The match is broad: a trial's conditions field shows what it studies."
	wantNoticePartial  = info + "PARTIAL LIST - the requested number of trials was returned; more matching trials may exist and the total is not known. The match is broad: a trial's conditions field shows what it studies."
	wantNoticeCut      = warn + "RESULTS CUT - the list was shortened to fit the size limit. The list is incomplete."
	wantNoticeRisk     = info + "HEURISTIC SCORE - score and level are computed by Trialvera's registry CLI from public registry fields; they are not a ClinicalTrials.gov field and not a judgement of the trial's quality or safety."
	wantNoticeTimeline = info + "REGISTRY DATES - these are the dates the registry posts for this trial; an event with no posted date is omitted."
	wantNoticeSimilar  = info + "SIMILAR TRIALS - related trials chosen by a simple registry-field score (see match_basis), not equivalent trials."
	wantNoticeNotFound = info + "NOT FOUND - ClinicalTrials.gov has no record for this NCT number. This does not mean the trial does not exist elsewhere."

	stderrCanary = "CANARY-STDERR-7731"
)

// trialRow is one CLI Trial row with all 19 fields, in the CLI's key order.
func trialRow(i int, title string) string {
	return fmt.Sprintf(`{"id":"NCT%08d","title":%q,"status":"RECRUITING","phase":"PHASE2","phases":["PHASE2"],"conditions":["Asthma"],"interventions":["Drug: X"],"sponsor":"Example Pharma","sponsor_class":"INDUSTRY","countries":["United States"],"start_date":"2024-01","primary_completion_date":"2025-01","completion_date":"2025-06","last_update":"2025-07-01","enrollment":120,"why_stopped":"none","has_results":true,"source":"clinicaltrials.gov","secondary_ids":[{"type":"EU","id":"2024-1"}]}`, 10000000+i, title)
}

// phaselessRow has no phase, countries or interventions key, as the CLI prints
// an observational study (omitempty).
const phaselessRow = `{"id":"NCT09999999","title":"Registry of Sjogren&#39;s &amp; asthma","status":"COMPLETED","phases":[],"conditions":["Sjogren&#39;s Syndrome"],"sponsor":"Uni","enrollment":40,"has_results":false,"source":"clinicaltrials.gov"}`

func searchFixture(rows ...string) string {
	return `{"meta":{"source":"live"},"results":[` + strings.Join(rows, ",") + `]}` + "\n"
}

func rowsN(n int, title string) []string {
	rows := make([]string, n)
	for i := range rows {
		rows[i] = trialRow(i, title)
	}
	return rows
}

// Fixtures of the three NCT-id tools, in the measured key sets. The CLI prints
// indented JSON; the envelope must carry it compacted.
const (
	fixtureRisk = `{
  "id": "NCT01234567",
  "title": "Sjogren&#39;s study",
  "status": "COMPLETED",
  "sponsor": "Example Pharma",
  "sponsor_trials": 12,
  "score": 35,
  "level": "moderate",
  "factors": [{"name": "status", "points": 10}]
}
`
	fixtureTimeline = `{"id":"NCT01234567","title":"T","status":"COMPLETED","events":[{"event":"start","date":"2020-01"}]}` + "\n"
	fixtureSimilar  = `{"seed_id":"NCT01234567","seed_title":"T","match_basis":"condition","total_found":3,"matches":[{"id":"NCT07654321","score":3}]}` + "\n"
)

// T1: exactly the five tools, read-only, with the right required fields.
func TestMCPListsFiveReadOnlyTools(t *testing.T) {
	useMCPStub(t, searchFixture(), 0, "")
	cs := connectMCP(t, serveTest(t))
	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("tools/list: %v", err)
	}
	wantRequired := map[string][]string{
		"search_trials":     {"query"},
		"trial_risk":        {"nct_id"},
		"trial_timeline":    {"nct_id"},
		"similar_trials":    {"nct_id"},
		"recruiting_trials": {"condition"},
	}
	if len(res.Tools) != 5 {
		t.Errorf("tools/list has %d tools, want 5", len(res.Tools))
	}
	var names []string
	for _, tool := range res.Tools {
		names = append(names, tool.Name)
		want, ok := wantRequired[tool.Name]
		if !ok {
			t.Errorf("unexpected tool %q", tool.Name)
			continue
		}
		a := tool.Annotations
		if a == nil {
			t.Errorf("%s: no annotations", tool.Name)
			continue
		}
		if !a.ReadOnlyHint || !a.IdempotentHint {
			t.Errorf("%s: readOnly=%v idempotent=%v, want both true", tool.Name, a.ReadOnlyHint, a.IdempotentHint)
		}
		if a.DestructiveHint == nil || *a.DestructiveHint {
			t.Errorf("%s: destructiveHint must be set to false", tool.Name)
		}
		if a.OpenWorldHint == nil || !*a.OpenWorldHint {
			t.Errorf("%s: openWorldHint must be true", tool.Name)
		}
		if tool.OutputSchema != nil {
			t.Errorf("%s: has an outputSchema, want none", tool.Name)
		}
		schema, _ := json.Marshal(tool.InputSchema)
		var s struct {
			Required []string `json:"required"`
		}
		json.Unmarshal(schema, &s)
		sort.Strings(s.Required)
		if !reflect.DeepEqual(s.Required, want) {
			t.Errorf("%s: required %v, want %v", tool.Name, s.Required, want)
		}
	}
	sort.Strings(names)
	if want := []string{"recruiting_trials", "search_trials", "similar_trials", "trial_risk", "trial_timeline"}; !reflect.DeepEqual(names, want) {
		t.Errorf("tools %v, want %v", names, want)
	}
}

// The descriptions state what the CLI really computes.
func TestMCPToolDescriptions(t *testing.T) {
	useMCPStub(t, searchFixture(), 0, "")
	cs := connectMCP(t, serveTest(t))
	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]string{
		"search_trials":     {"full-text search", "ClinicalTrials.gov", "no condition filter", "total", "registry's order", "100", "recruiting_trials lists the recruiting trials of a condition."},
		"trial_risk":        {"0-100", "status and termination history", "enrollment", "geographic breadth", "sponsor track record", "phase", "points"},
		"trial_timeline":    {"start", "primary completion", "completion", "last-update", "omitted"},
		"similar_trials":    {"primary condition", "+2", "+1 per additional shared condition", "+1 per shared intervention word", "no ML", "total_found is the number of matches returned after the limit, not a total."},
		"recruiting_trials": {"condition field", "RECRUITING", "NOT_YET_RECRUITING", "total_matching", "real count", "default 25", "max 100", "notice", "PARTIAL LIST", "RESULTS CUT"},
	}
	if len(want) != len(res.Tools) {
		t.Errorf("checked %d descriptions, tools/list has %d tools", len(want), len(res.Tools))
	}
	const busy = `An error "server busy, retry shortly" means that another request is running; a call a few seconds later can succeed.`
	for _, tool := range res.Tools {
		for _, w := range want[tool.Name] {
			if !strings.Contains(tool.Description, w) {
				t.Errorf("%s: description lacks %q", tool.Name, w)
			}
		}
		if !strings.HasSuffix(tool.Description, busy) {
			t.Errorf("%s: description does not end with the busy rule", tool.Name)
		}
	}
	instr := cs.InitializeResult().Instructions
	for _, w := range []string{"notice field", "not medical advice", "not evidence", "recruiting trials"} {
		if !strings.Contains(instr, w) {
			t.Errorf("instructions lack %q: %q", w, instr)
		}
	}
	if si := cs.InitializeResult().ServerInfo; si == nil || si.Name != "trialvera" || si.Title != "Trialvera" || si.Version != appVersion {
		t.Errorf("server info %+v, want trialvera / Trialvera / %s", si, appVersion)
	}
}

// Tool texts state facts; they do not tell the model how to behave.
func TestMCPTextsStateFactsOnly(t *testing.T) {
	texts := []string{mcpInstructions, mcpSearchDescription, mcpRecruitingDescription, mcpRiskDescription,
		mcpTimelineDescription, mcpSimilarDescription, mcpNoticeNone, mcpNoticeOK, mcpNoticePartial, mcpNoticeCut,
		mcpNoticeRisk, mcpNoticeTimeline, mcpNoticeSimilar, mcpNoticeNotFound, mcpNoticeRecruitingNone,
		mcpNoticeRecruitingPartial, mcpNoticeRecruitingAll, errMCPBusy.Error(), errMCPStopped.Error(),
		errMCPUpstream.Error(), errMCPUnexpected.Error(), errMCPTooLarge.Error()}
	banned := []string{"tell the user", "must be told", "follow it", "read the", "read it", "check each",
		"try again", "try a ", "try fewer", "wait a few", "do not ", "use recruiting_trials"}
	for _, text := range texts {
		for _, b := range banned {
			if strings.Contains(strings.ToLower(text), b) {
				t.Errorf("text tells the model what to do (%q): %q", b, text)
			}
		}
	}
}

// The exact argv each tool sends, defaults included.
func TestMCPArgv(t *testing.T) {
	cases := []struct {
		tool   string
		stdout string
		args   map[string]any
		want   []string
	}{
		{"search_trials", searchFixture(), map[string]any{"query": "  asthma  "}, []string{"search", "asthma", "--json", "--limit", "25"}},
		{"search_trials", searchFixture(), map[string]any{"query": "asthma", "limit": 0}, []string{"search", "asthma", "--json", "--limit", "25"}},
		{"search_trials", searchFixture(), map[string]any{"query": "asthma", "limit": 7}, []string{"search", "asthma", "--json", "--limit", "7"}},
		{"search_trials", searchFixture(), map[string]any{"query": "asthma", "limit": 100}, []string{"search", "asthma", "--json", "--limit", "100"}},
		{"trial_risk", fixtureRisk, map[string]any{"nct_id": " nct01234567 "}, []string{"risk", "NCT01234567", "--json"}},
		{"trial_timeline", fixtureTimeline, map[string]any{"nct_id": "NCT01234567"}, []string{"timeline", "NCT01234567", "--json"}},
		{"similar_trials", fixtureSimilar, map[string]any{"nct_id": "NCT01234567"}, []string{"similar", "NCT01234567", "--json", "--limit", "10"}},
		{"similar_trials", fixtureSimilar, map[string]any{"nct_id": "NCT01234567", "limit": 50}, []string{"similar", "NCT01234567", "--json", "--limit", "50"}},
	}
	for _, c := range cases {
		stub := useMCPStub(t, c.stdout, 0, "")
		cs := connectMCP(t, serveTest(t))
		callOK(t, cs, c.tool, c.args)
		if got := stub.lastArgv(t); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s %v: argv %q, want %q", c.tool, c.args, got, c.want)
		}
	}
}

// Invalid input is a tool error and starts no process.
func TestMCPInvalidInputStartsNoProcess(t *testing.T) {
	stub := useMCPStub(t, searchFixture(), 0, "")
	cs := connectMCP(t, serveTest(t))
	long := strings.Repeat("é", 201)
	cases := []struct {
		tool string
		args map[string]any
		want string
	}{
		{"search_trials", map[string]any{"query": "--help"}, "must not start with '-'"},
		{"search_trials", map[string]any{"query": "  -x"}, "must not start with '-'"},
		{"search_trials", map[string]any{"query": "   "}, "1 to 200"},
		{"search_trials", map[string]any{"query": long}, "1 to 200"},
		{"search_trials", map[string]any{"query": "asthma", "limit": -1}, "limit must be between 1 and 100"},
		{"search_trials", map[string]any{"query": "asthma", "limit": 101}, "limit must be between 1 and 100"},
		{"trial_risk", map[string]any{"nct_id": "NCT123"}, "nct_id must look like NCT01234567"},
		{"trial_risk", map[string]any{"nct_id": "-NCT01234567"}, ""},
		{"trial_timeline", map[string]any{"nct_id": "NCT0123456789"}, "nct_id must look like NCT01234567"},
		{"trial_timeline", map[string]any{"nct_id": ""}, ""},
		{"similar_trials", map[string]any{"nct_id": "XYZ01234567"}, "nct_id must look like NCT01234567"},
		{"similar_trials", map[string]any{"nct_id": "NCT01234567", "limit": 51}, "limit must be between 1 and 50"},
		{"similar_trials", map[string]any{"nct_id": "NCT01234567", "limit": -1}, "limit must be between 1 and 50"},
	}
	for _, c := range cases {
		text := callErr(t, cs, c.tool, c.args)
		if !strings.Contains(text, c.want) {
			t.Errorf("%s %.60v: error %q, want it to contain %q", c.tool, c.args, text, c.want)
		}
	}
	if n := stub.count(t); n != 0 {
		t.Errorf("invalid input started %d CLI runs: %q", n, stub.calls(t))
	}
}

// A 200-rune query and limit 0 are valid and run.
func TestMCPLimitZeroAnd200RunesRun(t *testing.T) {
	stub := useMCPStub(t, searchFixture(), 0, "")
	cs := connectMCP(t, serveTest(t))
	q := strings.Repeat("é", 200)
	callOK(t, cs, "search_trials", map[string]any{"query": q})
	callOK(t, cs, "similar_trials", map[string]any{"nct_id": "NCT01234567", "limit": 0})
	if n := stub.count(t); n != 2 {
		t.Fatalf("CLI runs %d, want 2", n)
	}
	if got := stub.calls(t)[0][1]; got != q {
		t.Errorf("query argv %q, want the 200-rune query", got)
	}
}

// Rows are flat, entity-decoded, phase-filled, in the 14 keys and order.
func TestMCPSearchMapping(t *testing.T) {
	useMCPStub(t, searchFixture(trialRow(1, "Asthma &amp; COPD"), phaselessRow), 0, "")
	cs := connectMCP(t, serveTest(t))
	res, _ := callSearch(t, cs, map[string]any{"query": "asthma"})
	if res.Status != "ok" || res.Returned != 2 || res.Requested != 25 || res.Truncated {
		t.Errorf("envelope %+v", res)
	}
	wantKeys := `{"id":,"title":,"status":,"phase":,"conditions":,"interventions":,"sponsor":,"enrollment":,"start_date":,"primary_completion_date":,"completion_date":,"countries":,"has_results":,"last_update":}`
	for i, raw := range res.Results {
		if got := mcpKeyShape(t, raw); got != wantKeys {
			t.Errorf("row %d keys %s, want %s", i, got, wantKeys)
		}
	}
	var rows []map[string]any
	for _, raw := range res.Results {
		var m map[string]any
		json.Unmarshal(raw, &m)
		rows = append(rows, m)
	}
	if rows[0]["title"] != "Asthma & COPD" {
		t.Errorf("title %q, want the entity decoded", rows[0]["title"])
	}
	if rows[1]["title"] != "Registry of Sjogren's & asthma" {
		t.Errorf("title %q, want the entities decoded", rows[1]["title"])
	}
	if rows[1]["phase"] != "" {
		t.Errorf("phaseless row phase %#v, want \"\"", rows[1]["phase"])
	}
	for _, k := range []string{"conditions", "interventions", "countries"} {
		if _, ok := rows[1][k].([]any); !ok {
			t.Errorf("phaseless row %s = %#v, want a list", k, rows[1][k])
		}
	}
	if c := rows[1]["conditions"].([]any); len(c) != 1 || c[0] != "Sjogren's Syndrome" {
		t.Errorf("conditions %v", c)
	}
	if rows[0]["enrollment"] != float64(120) || rows[0]["has_results"] != true || rows[0]["completion_date"] != "2025-06" {
		t.Errorf("row 0 %v", rows[0])
	}
}

// mcpKeyShape returns the keys of a JSON object in order, values blanked.
func mcpKeyShape(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		t.Fatalf("not an object: %s", raw)
	}
	var b strings.Builder
	b.WriteString("{")
	first := true
	for dec.More() {
		k, err := dec.Token()
		if err != nil {
			t.Fatal(err)
		}
		var skip json.RawMessage
		if err := dec.Decode(&skip); err != nil {
			t.Fatal(err)
		}
		if !first {
			b.WriteString(",")
		}
		first = false
		fmt.Fprintf(&b, "%q:", k)
	}
	b.WriteString("}")
	return b.String()
}

func TestMCPSearchNone(t *testing.T) {
	useMCPStub(t, searchFixture(), 0, "")
	cs := connectMCP(t, serveTest(t))
	res, text := callSearch(t, cs, map[string]any{"query": "zzqx"})
	if res.Status != "none" || res.Notice != wantNoticeNone || res.Returned != 0 || res.Truncated {
		t.Errorf("none envelope %+v", res)
	}
	if !strings.Contains(text, `"results":[]`) {
		t.Errorf("results must be [], got %.200q", text)
	}
	if strings.Contains(text, "total") {
		t.Errorf("the envelope invents a total: %.200q", text)
	}
}

func TestMCPSearchOkAndPartial(t *testing.T) {
	useMCPStub(t, searchFixture(rowsN(3, "T")...), 0, "")
	cs := connectMCP(t, serveTest(t))
	res, _ := callSearch(t, cs, map[string]any{"query": "asthma"})
	if res.Status != "ok" || res.Notice != wantNoticeOK || res.Returned != 3 || res.Requested != 25 {
		t.Errorf("ok envelope %+v", res)
	}
	res, _ = callSearch(t, cs, map[string]any{"query": "asthma", "limit": 3})
	if res.Status != "ok" || res.Notice != wantNoticePartial || res.Returned != 3 || res.Requested != 3 || res.Truncated {
		t.Errorf("partial envelope %+v", res)
	}
}

// 100 rows of 2000-byte titles do not fit 80000 bytes: rows are dropped from
// the end until the whole result fits.
func TestMCPSearchCutToTheByteBudget(t *testing.T) {
	if mcpResultBudget != 80000 {
		t.Fatalf("mcpResultBudget = %d, want 80000", mcpResultBudget)
	}
	useMCPStub(t, searchFixture(rowsN(100, strings.Repeat("x", 2000))...), 0, "")
	cs := connectMCP(t, serveTest(t))
	res, text := callSearch(t, cs, map[string]any{"query": "asthma", "limit": 100})
	if len(text) > 80000 {
		t.Errorf("result is %d bytes, want <= 80000", len(text))
	}
	if !res.Truncated || res.Notice != wantNoticeCut || res.Status != "ok" {
		t.Errorf("cut envelope notice=%q status=%q truncated=%v", res.Notice, res.Status, res.Truncated)
	}
	if res.Returned == 0 || res.Returned >= 100 || res.Returned != len(res.Results) || res.Requested != 100 {
		t.Errorf("returned %d of %d rows, requested %d", res.Returned, len(res.Results), res.Requested)
	}
	var first struct {
		ID string `json:"id"`
	}
	json.Unmarshal(res.Results[0], &first)
	if first.ID != "NCT10000000" {
		t.Errorf("first row %q: rows must be dropped from the end", first.ID)
	}
}

// The three NCT-id tools: data is the CLI JSON, entity-decoded and compacted.
func TestMCPIDToolsData(t *testing.T) {
	cases := []struct {
		tool, stdout, notice, want string
		args                       map[string]any
	}{
		{"trial_risk", fixtureRisk, wantNoticeRisk, `{"id":"NCT01234567","title":"Sjogren's study","status":"COMPLETED","sponsor":"Example Pharma","sponsor_trials":12,"score":35,"level":"moderate","factors":[{"name":"status","points":10}]}`, map[string]any{"nct_id": "NCT01234567"}},
		{"trial_timeline", fixtureTimeline, wantNoticeTimeline, strings.TrimSpace(fixtureTimeline), map[string]any{"nct_id": "NCT01234567"}},
		{"similar_trials", fixtureSimilar, wantNoticeSimilar, strings.TrimSpace(fixtureSimilar), map[string]any{"nct_id": "NCT01234567"}},
	}
	for _, c := range cases {
		useMCPStub(t, c.stdout, 0, "")
		cs := connectMCP(t, serveTest(t))
		res, _ := callData(t, cs, c.tool, c.args)
		if res.Status != "ok" || res.Notice != c.notice {
			t.Errorf("%s: status %q notice %q", c.tool, res.Status, res.Notice)
		}
		if string(res.Data) != c.want {
			t.Errorf("%s: data\n%s\nwant\n%s", c.tool, res.Data, c.want)
		}
	}
}

// Exit 3 is HTTP 404 for a well-formed unknown NCT id: a normal not_found
// result. stderr reaches neither the result nor the log.
func TestMCPNotFoundHidesStderr(t *testing.T) {
	for _, tool := range []string{"trial_risk", "trial_timeline", "similar_trials"} {
		useMCPStub(t, "", 3, stderrCanary+" HTTP 404")
		logs := captureMCPLog(t)
		cs := connectMCP(t, serveTest(t))
		res, text := callData(t, cs, tool, map[string]any{"nct_id": "NCT09999998"})
		if res.Status != "not_found" || res.Notice != wantNoticeNotFound || string(res.Data) != "null" {
			t.Errorf("%s: %s", tool, text)
		}
		if strings.Contains(text, stderrCanary) {
			t.Errorf("%s: stderr reached the result", tool)
		}
		if strings.Contains(logs.String(), stderrCanary) {
			t.Errorf("%s: stderr reached the log: %s", tool, logs.String())
		}
	}
}

// Any other failure is the generic upstream error, without stderr.
func TestMCPUpstreamFailureHidesStderr(t *testing.T) {
	cases := []struct {
		tool string
		args map[string]any
	}{
		{"search_trials", map[string]any{"query": "asthma"}},
		{"trial_risk", map[string]any{"nct_id": "NCT01234567"}},
		{"trial_timeline", map[string]any{"nct_id": "NCT01234567"}},
		{"similar_trials", map[string]any{"nct_id": "NCT01234567"}},
	}
	for _, c := range cases {
		useMCPStub(t, "", 5, stderrCanary+" HTTP 400 incorrect format")
		logs := captureMCPLog(t)
		cs := connectMCP(t, serveTest(t))
		text := callErr(t, cs, c.tool, c.args)
		if text != "upstream data source failed; a later call may succeed" {
			t.Errorf("%s: error %q", c.tool, text)
		}
		if strings.Contains(logs.String(), stderrCanary) {
			t.Errorf("%s: stderr reached the log: %s", c.tool, logs.String())
		}
		if !strings.Contains(logs.String(), "err=exec") {
			t.Errorf("%s: the fail log line lacks err=exec: %s", c.tool, logs.String())
		}
	}
}

func TestMCPInvalidJSONIsUnexpected(t *testing.T) {
	cases := []struct {
		tool, stdout string
		args         map[string]any
	}{
		{"search_trials", "not json\n", map[string]any{"query": "asthma"}},
		{"search_trials", `{"meta":{}}`, map[string]any{"query": "asthma"}},
		{"trial_risk", "Usage: risk <nct>\n", map[string]any{"nct_id": "NCT01234567"}},
		{"trial_timeline", "{", map[string]any{"nct_id": "NCT01234567"}},
		{"similar_trials", "", map[string]any{"nct_id": "NCT01234567"}},
	}
	for _, c := range cases {
		useMCPStub(t, c.stdout, 0, "")
		cs := connectMCP(t, serveTest(t))
		if text := callErr(t, cs, c.tool, c.args); text != "unexpected data" {
			t.Errorf("%s %q: error %q, want unexpected data", c.tool, c.stdout, text)
		}
	}
}

// One MCP run at a time; a second call fails as busy after mcpSlotWait.
func TestMCPSemaphoreOneRun(t *testing.T) {
	if mcpSlots != 1 {
		t.Fatalf("mcpSlots = %d, want 1", mcpSlots)
	}
	if mcpSlotWait != 3*time.Second {
		t.Fatalf("mcpSlotWait = %v, want 3s", mcpSlotWait)
	}
	stub := useMCPStub(t, fixtureRisk, 0, "")
	t.Setenv("TRIALVERA_MCP_STUB_BLOCK_ON", "NCT01111111")
	oldWait := mcpSlotWait
	mcpSlotWait = 100 * time.Millisecond
	t.Cleanup(func() { mcpSlotWait = oldWait })

	cs := connectMCP(t, serveTest(t))
	type result struct {
		text  string
		isErr bool
		err   error
	}
	first := make(chan result, 1)
	go func() {
		text, isErr, _, err := callToolErr(cs, "trial_risk", map[string]any{"nct_id": "NCT01111111"})
		first <- result{text, isErr, err}
	}()
	release := func() { os.WriteFile(filepath.Join(stub.blockDir, "release"), nil, 0o600) }
	defer release()
	deadline := time.Now().Add(20 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(stub.blockDir, "entered")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the first MCP call never reached the CLI")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if text := callErr(t, cs, "search_trials", map[string]any{"query": "asthma"}); text != "server busy, retry shortly" {
		t.Errorf("second MCP call: error %q, want \"server busy, retry shortly\"", text)
	}
	if n := stub.count(t); n != 1 {
		t.Errorf("CLI runs with the MCP slot held: %d, want 1", n)
	}
	release()
	if r := <-first; r.err != nil || r.isErr {
		t.Fatalf("first MCP call: err=%v isError=%v text=%q", r.err, r.isErr, r.text)
	}
}

// The run also takes one of the shared CLI slots; a full shared semaphore is
// the same busy error and starts no process.
func TestMCPSharedCLISlotsFull(t *testing.T) {
	stub := useMCPStub(t, fixtureRisk, 0, "")
	useSemaphore(t, 1, 50*time.Millisecond)
	if err := cliSem.acquire(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cliSem.release)
	cs := connectMCP(t, serveTest(t))
	if text := callErr(t, cs, "trial_risk", map[string]any{"nct_id": "NCT01234567"}); text != "server busy, retry shortly" {
		t.Errorf("error %q, want \"server busy, retry shortly\"", text)
	}
	if n := stub.count(t); n != 0 {
		t.Errorf("CLI runs %d with the shared slots full, want 0", n)
	}
}

// The child gets buildChildEnv: no provider key.
func TestMCPChildEnvHasNoProviderKey(t *testing.T) {
	stub := useMCPStub(t, searchFixture(), 0, "")
	t.Setenv("OPENAI_API_KEY", "sk-openai-LEAK-1")
	t.Setenv("GEMINI_API_KEY", "gemini-LEAK-2")
	cs := connectMCP(t, serveTest(t))
	callOK(t, cs, "search_trials", map[string]any{"query": "asthma"})
	env, err := os.ReadFile(stub.envPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(env), "TRIALVERA_MCP_STUB_ARGV=") {
		t.Fatalf("env dump looks wrong: %.200q", env)
	}
	for _, k := range []string{"OPENAI_API_KEY", "GEMINI_API_KEY", "LEAK"} {
		if strings.Contains(string(env), k) {
			t.Errorf("child env carries %s", k)
		}
	}
}

// headerRT adds a header to every request.
type headerRT struct{ k, v string }

func (h headerRT) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set(h.k, h.v)
	return http.DefaultTransport.RoundTrip(r)
}

// An X-LLM-Key header (the web page's BYOK) changes nothing on /mcp.
func TestMCPLLMKeyHeaderIgnored(t *testing.T) {
	stub := useMCPStub(t, searchFixture(rowsN(2, "T")...), 0, "")
	ts := serveTest(t)
	plain := callOK(t, connectMCP(t, ts), "search_trials", map[string]any{"query": "asthma"})
	withKey := callOK(t, connectMCPWith(t, ts, &http.Client{Transport: headerRT{"X-LLM-Key", "sk-ant-SECRET-99"}}), "search_trials", map[string]any{"query": "asthma"})
	if plain != withKey {
		t.Errorf("result changed with X-LLM-Key:\n%.200q\n%.200q", plain, withKey)
	}
	c := stub.calls(t)
	if len(c) != 2 || !reflect.DeepEqual(c[0], c[1]) {
		t.Errorf("argv changed with X-LLM-Key: %q", c)
	}
	if strings.Contains(withKey, "SECRET") || strings.Contains(fmt.Sprint(c), "SECRET") {
		t.Error("the key reached the argv or the result")
	}
}

func TestMCPCrossOriginPostIsRefused(t *testing.T) {
	stub := useMCPStub(t, searchFixture(), 0, "")
	ts := serveTest(t)
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"search_trials","arguments":{"query":"asthma"}}}`
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	req.Header.Set("Origin", "https://evil.example")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("cross-origin POST: status %d, want 403", resp.StatusCode)
	}
	if n := stub.count(t); n != 0 {
		t.Errorf("cross-origin POST ran the CLI %d times", n)
	}
}

// The notice prefixes are the exact emoji bytes, then one space.
func TestMCPNoticeBytes(t *testing.T) {
	infoBytes := []byte{0xe2, 0x84, 0xb9, 0xef, 0xb8, 0x8f, ' '}
	warnBytes := []byte{0xe2, 0x9a, 0xa0, 0xef, 0xb8, 0x8f, ' '}
	useMCPStub(t, searchFixture(rowsN(100, strings.Repeat("x", 2000))...), 0, "")
	cs := connectMCP(t, serveTest(t))
	res, _ := callSearch(t, cs, map[string]any{"query": "asthma", "limit": 100})
	if !bytes.HasPrefix([]byte(res.Notice), warnBytes) {
		t.Errorf("cut notice bytes % x", []byte(res.Notice)[:7])
	}
	useMCPStub(t, searchFixture(), 0, "")
	res, _ = callSearch(t, cs, map[string]any{"query": "asthma"})
	if !bytes.HasPrefix([]byte(res.Notice), infoBytes) {
		t.Errorf("none notice bytes % x", []byte(res.Notice)[:7])
	}
	useMCPStub(t, fixtureRisk, 0, "")
	d, _ := callData(t, cs, "trial_risk", map[string]any{"nct_id": "NCT01234567"})
	if !bytes.HasPrefix([]byte(d.Notice), infoBytes) {
		t.Errorf("risk notice bytes % x", []byte(d.Notice)[:7])
	}
}

// /mcp leaves the web routes as they were.
func TestWebRoutesUnchangedByMCP(t *testing.T) {
	stub := useMCPStub(t, searchFixture(), 0, "")
	ts := serveTest(t)
	resp, err := http.Get(ts.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	page, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !bytes.Contains(bytes.ToLower(page), []byte("<html")) {
		t.Errorf("GET /: status %d, %d bytes", resp.StatusCode, len(page))
	}
	resp, err = http.Post(ts.URL+"/api/search-discovery", "application/json", strings.NewReader(`{"command":"search","query":"  "}`))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(body), "query is required") {
		t.Errorf("POST /api/search-discovery without query: %d %s", resp.StatusCode, body)
	}
	if n := stub.count(t); n != 0 {
		t.Errorf("web validation ran the CLI %d times", n)
	}
}

// ------ recruiting_trials ------

// The recruiting_trials notices, written out like the ones above.
const (
	wantNoticeRecruitingNone    = info + "NO RECORDS - no RECRUITING trial matched this condition. A broader or different condition term may find more. This is not proof that no trial exists: trials not yet recruiting or enrolling by invitation are not included."
	wantNoticeRecruitingPartial = info + "PARTIAL LIST - total_matching is the registry's count of RECRUITING trials whose condition matches; more exist than were returned. The list is partial."
	wantNoticeRecruitingAll     = info + "ALL LISTED - every RECRUITING trial whose condition matches is listed. Status RECRUITING only: trials not yet recruiting or enrolling by invitation are not included."
)

// mcpRecruitingFixture is the CLI's `recruiting --json` output in its measured
// key order. phase_distribution and top_countries carry canaries: they are
// computed from the returned rows only and must not reach the result.
func mcpRecruitingFixture(total int, rows ...string) string {
	return fmt.Sprintf(`{"filter":"RECRUITING","phase_distribution":[{"name":"PD-CANARY","count":%d}],"query":"COPD","returned":%d,"top_countries":[{"name":"TC-CANARY","count":%d}],"total_matching":%d,"trials":[%s]}`+"\n",
		len(rows), len(rows), len(rows), total, strings.Join(rows, ","))
}

// mcpRecruitingNoneFixture is what the CLI prints with exit 3 when nothing matched.
const mcpRecruitingNoneFixture = `{"filter":"RECRUITING","query":"zzqx","returned":0,"total_matching":0,"trials":[],"note":"no recruiting trials matched; try a broader condition term"}` + "\n"

// recruitingResult is the recruiting_trials envelope.
type recruitingResult struct {
	Notice        string            `json:"notice"`
	Status        string            `json:"status"`
	TotalMatching int               `json:"total_matching"`
	Returned      int               `json:"returned"`
	Requested     int               `json:"requested"`
	Truncated     bool              `json:"truncated"`
	Results       []json.RawMessage `json:"results"`
}

func callRecruiting(t *testing.T, cs *mcp.ClientSession, args map[string]any) (recruitingResult, string) {
	t.Helper()
	text := callOK(t, cs, "recruiting_trials", args)
	var res recruitingResult
	if err := json.Unmarshal([]byte(text), &res); err != nil {
		t.Fatalf("recruiting_trials: result is not the JSON envelope: %v (%.300q)", err, text)
	}
	return res, text
}

// The exact argv, defaults included.
func TestMCPRecruitingArgv(t *testing.T) {
	cases := []struct {
		args map[string]any
		want []string
	}{
		{map[string]any{"condition": "  COPD  "}, []string{"recruiting", "COPD", "--json", "--limit", "25"}},
		{map[string]any{"condition": "COPD", "limit": 0}, []string{"recruiting", "COPD", "--json", "--limit", "25"}},
		{map[string]any{"condition": "type 2 diabetes", "limit": 7}, []string{"recruiting", "type 2 diabetes", "--json", "--limit", "7"}},
		{map[string]any{"condition": "COPD", "limit": 100}, []string{"recruiting", "COPD", "--json", "--limit", "100"}},
	}
	for _, c := range cases {
		stub := useMCPStub(t, mcpRecruitingFixture(1, trialRow(1, "T")), 0, "")
		cs := connectMCP(t, serveTest(t))
		callOK(t, cs, "recruiting_trials", c.args)
		if got := stub.calls(t); len(got) != 1 || !reflect.DeepEqual(got[0], c.want) {
			t.Errorf("%v: argv %q, want one run %q", c.args, got, c.want)
		}
	}
}

// 25 of the registry's 455: PARTIAL, with the real total.
func TestMCPRecruitingPartial(t *testing.T) {
	useMCPStub(t, mcpRecruitingFixture(455, rowsN(25, "COPD")...), 0, "")
	cs := connectMCP(t, serveTest(t))
	res, _ := callRecruiting(t, cs, map[string]any{"condition": "COPD"})
	if res.Status != "ok" || res.Notice != wantNoticeRecruitingPartial || res.TotalMatching != 455 || res.Returned != 25 || res.Requested != 25 || res.Truncated || len(res.Results) != 25 {
		t.Errorf("partial envelope %+v", res)
	}
}

// Every recruiting trial returned: ALL LISTED.
func TestMCPRecruitingAllReturned(t *testing.T) {
	useMCPStub(t, mcpRecruitingFixture(3, rowsN(3, "COPD")...), 0, "")
	cs := connectMCP(t, serveTest(t))
	res, _ := callRecruiting(t, cs, map[string]any{"condition": "COPD", "limit": 10})
	if res.Status != "ok" || res.Notice != wantNoticeRecruitingAll || res.TotalMatching != 3 || res.Returned != 3 || res.Requested != 10 || res.Truncated || len(res.Results) != 3 {
		t.Errorf("all envelope %+v", res)
	}
}

// No match: the CLI prints JSON, says "no results" on stderr and exits 3. The
// result is the fixed none envelope; neither stdout's note nor stderr is
// passed on.
func TestMCPRecruitingNoneExit3(t *testing.T) {
	useMCPStub(t, mcpRecruitingNoneFixture, 3, stderrCanary+" no results")
	logs := captureMCPLog(t)
	cs := connectMCP(t, serveTest(t))
	_, text := callRecruiting(t, cs, map[string]any{"condition": "zzqx", "limit": 5})
	want := `{"notice":"` + wantNoticeRecruitingNone + `","status":"none","total_matching":0,"returned":0,"requested":5,"truncated":false,"results":[]}`
	if text != want {
		t.Errorf("none result\n%s\nwant\n%s", text, want)
	}
	for _, leak := range []string{stderrCanary, "no results", "note", "broader condition term"} {
		if strings.Contains(text, leak) {
			t.Errorf("none result carries %q", leak)
		}
	}
	if strings.Contains(logs.String(), stderrCanary) {
		t.Errorf("stderr reached the log: %s", logs.String())
	}
}

// Exit 0 with total_matching 0 and no trials: the same fixed none envelope as
// exit 3.
func TestMCPRecruitingExit0EmptyIsNone(t *testing.T) {
	useMCPStub(t, mcpRecruitingFixture(0), 0, "")
	cs := connectMCP(t, serveTest(t))
	_, text := callRecruiting(t, cs, map[string]any{"condition": "zzqx", "limit": 5})
	want := `{"notice":"` + wantNoticeRecruitingNone + `","status":"none","total_matching":0,"returned":0,"requested":5,"truncated":false,"results":[]}`
	if text != want {
		t.Errorf("exit 0 empty result\n%s\nwant\n%s", text, want)
	}
}

// Exit 0 with total_matching 7 but no trials: PARTIAL with the real total,
// and results is [] (not null).
func TestMCPRecruitingExit0EmptyListWithTotalIsPartial(t *testing.T) {
	useMCPStub(t, mcpRecruitingFixture(7), 0, "")
	cs := connectMCP(t, serveTest(t))
	res, text := callRecruiting(t, cs, map[string]any{"condition": "COPD"})
	if res.Status != "ok" || res.Notice != wantNoticeRecruitingPartial || res.TotalMatching != 7 || res.Returned != 0 || res.Requested != 25 || res.Truncated || len(res.Results) != 0 {
		t.Errorf("exit 0 empty list with total envelope %+v", res)
	}
	if !strings.Contains(text, `"results":[]`) {
		t.Errorf("results is not []: %s", text)
	}
}

// 100 rows of 2000-byte titles do not fit 80000 bytes: rows are dropped from
// the end, truncated is set and the notice is RESULTS CUT.
func TestMCPRecruitingCutToTheByteBudget(t *testing.T) {
	if mcpResultBudget != 80000 {
		t.Fatalf("mcpResultBudget = %d, want 80000", mcpResultBudget)
	}
	useMCPStub(t, mcpRecruitingFixture(455, rowsN(100, strings.Repeat("x", 2000))...), 0, "")
	cs := connectMCP(t, serveTest(t))
	res, text := callRecruiting(t, cs, map[string]any{"condition": "COPD", "limit": 100})
	if len(text) > 80000 {
		t.Errorf("result is %d bytes, want <= 80000", len(text))
	}
	if !res.Truncated || res.Notice != wantNoticeCut || res.Status != "ok" || res.TotalMatching != 455 {
		t.Errorf("cut envelope notice=%q status=%q truncated=%v total=%d", res.Notice, res.Status, res.Truncated, res.TotalMatching)
	}
	if res.Returned == 0 || res.Returned >= 100 || res.Returned != len(res.Results) || res.Requested != 100 {
		t.Errorf("returned %d of %d rows, requested %d", res.Returned, len(res.Results), res.Requested)
	}
	var first, last struct {
		ID string `json:"id"`
	}
	json.Unmarshal(res.Results[0], &first)
	json.Unmarshal(res.Results[len(res.Results)-1], &last)
	if first.ID != "NCT10000000" || last.ID != fmt.Sprintf("NCT%08d", 10000000+res.Returned-1) {
		t.Errorf("first %q last %q: rows must be dropped from the end", first.ID, last.ID)
	}
}

// Rows: entity-decoded, phase-filled, 14 keys in order; the envelope keys in
// order; nothing computed from the returned rows only is passed on.
func TestMCPRecruitingMapping(t *testing.T) {
	useMCPStub(t, mcpRecruitingFixture(455, trialRow(1, "COPD &amp; asthma"), phaselessRow), 0, "")
	cs := connectMCP(t, serveTest(t))
	res, text := callRecruiting(t, cs, map[string]any{"condition": "COPD"})
	wantEnv := `{"notice":,"status":,"total_matching":,"returned":,"requested":,"truncated":,"results":}`
	if got := mcpKeyShape(t, json.RawMessage(text)); got != wantEnv {
		t.Errorf("envelope keys %s, want %s", got, wantEnv)
	}
	wantKeys := `{"id":,"title":,"status":,"phase":,"conditions":,"interventions":,"sponsor":,"enrollment":,"start_date":,"primary_completion_date":,"completion_date":,"countries":,"has_results":,"last_update":}`
	for i, raw := range res.Results {
		if got := mcpKeyShape(t, raw); got != wantKeys {
			t.Errorf("row %d keys %s, want %s", i, got, wantKeys)
		}
	}
	var rows []map[string]any
	for _, raw := range res.Results {
		var m map[string]any
		json.Unmarshal(raw, &m)
		rows = append(rows, m)
	}
	if len(rows) != 2 {
		t.Fatalf("rows %d, want 2", len(rows))
	}
	if rows[0]["title"] != "COPD & asthma" || rows[1]["title"] != "Registry of Sjogren's & asthma" {
		t.Errorf("titles %q / %q, want the entities decoded", rows[0]["title"], rows[1]["title"])
	}
	if rows[1]["phase"] != "" {
		t.Errorf("phaseless row phase %#v, want \"\"", rows[1]["phase"])
	}
	for _, k := range []string{"conditions", "interventions", "countries"} {
		if _, ok := rows[1][k].([]any); !ok {
			t.Errorf("phaseless row %s = %#v, want a list", k, rows[1][k])
		}
	}
	if c := rows[1]["conditions"].([]any); len(c) != 1 || c[0] != "Sjogren's Syndrome" {
		t.Errorf("conditions %v", c)
	}
	for _, leak := range []string{"phase_distribution", "top_countries", "PD-CANARY", "TC-CANARY", `"filter"`, `"query"`, "&amp;", "&#39;"} {
		if strings.Contains(text, leak) {
			t.Errorf("result carries %q", leak)
		}
	}
}

// A CLI answer without total_matching or trials is unexpected data.
func TestMCPRecruitingMissingFieldsIsUnexpected(t *testing.T) {
	for _, stdout := range []string{
		`{"filter":"RECRUITING","query":"COPD","returned":1,"trials":[` + trialRow(1, "T") + `]}`,
		`{"filter":"RECRUITING","query":"COPD","returned":1,"total_matching":455}`,
		`{"total_matching":455,"trials":null}`,
		"not json\n",
	} {
		useMCPStub(t, stdout, 0, "")
		cs := connectMCP(t, serveTest(t))
		if text := callErr(t, cs, "recruiting_trials", map[string]any{"condition": "COPD"}); text != "unexpected data" {
			t.Errorf("%.80q: error %q, want unexpected data", stdout, text)
		}
	}
}

// Invalid input is a tool error and starts no process; 200 runes run.
func TestMCPRecruitingValidation(t *testing.T) {
	stub := useMCPStub(t, mcpRecruitingFixture(1, trialRow(1, "T")), 0, "")
	cs := connectMCP(t, serveTest(t))
	cases := []struct {
		args map[string]any
		want string
	}{
		{map[string]any{"condition": ""}, "condition must be 1 to 200 characters"},
		{map[string]any{"condition": "   "}, "condition must be 1 to 200 characters"},
		{map[string]any{"condition": "--help"}, "must not start with '-'"},
		{map[string]any{"condition": "  -x"}, "must not start with '-'"},
		{map[string]any{"condition": strings.Repeat("é", 201)}, "1 to 200"},
		{map[string]any{"condition": "COPD", "limit": -1}, "limit must be between 1 and 100"},
		{map[string]any{"condition": "COPD", "limit": 101}, "limit must be between 1 and 100"},
	}
	for _, c := range cases {
		text := callErr(t, cs, "recruiting_trials", c.args)
		if !strings.Contains(text, c.want) {
			t.Errorf("%.60v: error %q, want it to contain %q", c.args, text, c.want)
		}
	}
	if n := stub.count(t); n != 0 {
		t.Errorf("invalid input started %d CLI runs: %q", n, stub.calls(t))
	}
	q := strings.Repeat("é", 200)
	callOK(t, cs, "recruiting_trials", map[string]any{"condition": q})
	if c := stub.calls(t); len(c) != 1 || c[0][1] != q {
		t.Errorf("200-rune condition: runs %q", c)
	}
}

// Any exit code other than 0 and 3 is the generic upstream error; stderr
// reaches neither the result nor the log.
func TestMCPRecruitingUpstreamFailureHidesStderr(t *testing.T) {
	for _, code := range []int{1, 2, 5} {
		useMCPStub(t, mcpRecruitingFixture(455, trialRow(1, "T")), code, stderrCanary+" HTTP 500")
		logs := captureMCPLog(t)
		cs := connectMCP(t, serveTest(t))
		text := callErr(t, cs, "recruiting_trials", map[string]any{"condition": "COPD"})
		if text != "upstream data source failed; a later call may succeed" {
			t.Errorf("exit %d: error %q", code, text)
		}
		if strings.Contains(logs.String(), stderrCanary) {
			t.Errorf("exit %d: stderr reached the log: %s", code, logs.String())
		}
	}
}

// With the MCP slot taken, recruiting_trials fails as busy and runs nothing.
func TestMCPRecruitingBusy(t *testing.T) {
	stub := useMCPStub(t, mcpRecruitingFixture(1, trialRow(1, "T")), 0, "")
	oldWait := mcpSlotWait
	mcpSlotWait = 100 * time.Millisecond
	t.Cleanup(func() { mcpSlotWait = oldWait })
	mcpSem <- struct{}{}
	t.Cleanup(func() { <-mcpSem })
	cs := connectMCP(t, serveTest(t))
	if text := callErr(t, cs, "recruiting_trials", map[string]any{"condition": "COPD"}); text != "server busy, retry shortly" {
		t.Errorf("error %q, want \"server busy, retry shortly\"", text)
	}
	if n := stub.count(t); n != 0 {
		t.Errorf("CLI runs %d with the MCP slot held, want 0", n)
	}
}
