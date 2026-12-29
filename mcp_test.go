package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
// The child CLI is faked the way the other tests in this package fake it: a
// small Go program, compiled once, that CLI_BIN points at. Its behaviour comes
// from environment variables the test sets (runCLI passes the environment on):
//
//   - RETRACTIS_MCP_STUB_STDOUT: a file whose bytes it prints to stdout.
//   - RETRACTIS_MCP_STUB_STDERR: a line it prints to stderr.
//   - RETRACTIS_MCP_STUB_EXIT: its exit code.
//   - RETRACTIS_MCP_STUB_ARGV: a file it appends its argv to, one JSON array
//     per run, so a test can read the exact argv and count the runs.
//   - RETRACTIS_MCP_STUB_BLOCK_ON / _BLOCK_DIR: a run whose argv contains that
//     value creates <dir>/entered and waits until <dir>/release exists.
const mcpStubSrc = `package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

func main() {
	if p := os.Getenv("RETRACTIS_MCP_STUB_ARGV"); p != "" {
		b, _ := json.Marshal(os.Args[1:])
		if f, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
			f.Write(append(b, '\n'))
			f.Close()
		}
	}
	if blk := os.Getenv("RETRACTIS_MCP_STUB_BLOCK_ON"); blk != "" {
		for _, a := range os.Args[1:] {
			if a != blk {
				continue
			}
			dir := os.Getenv("RETRACTIS_MCP_STUB_BLOCK_DIR")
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
	if p := os.Getenv("RETRACTIS_MCP_STUB_STDOUT"); p != "" {
		b, _ := os.ReadFile(p)
		os.Stdout.Write(b)
	}
	if s := os.Getenv("RETRACTIS_MCP_STUB_STDERR"); s != "" {
		fmt.Fprintln(os.Stderr, s)
	}
	code := 0
	fmt.Sscanf(os.Getenv("RETRACTIS_MCP_STUB_EXIT"), "%d", &code)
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
		dir, err := os.MkdirTemp("", "retractis-mcp-stub-")
		if err != nil {
			mcpStubErr = err
			return
		}
		mcpStubDir = dir
		if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte(mcpStubSrc), 0o600); err != nil {
			mcpStubErr = err
			return
		}
		if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module mcpstub\n\ngo 1.26\n"), 0o600); err != nil {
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
	blockDir string
}

// useMCPStub points CLI_BIN at the stub, which prints stdout, writes stderr
// and exits with code. CROSSREF_MAILTO is emptied so no --mailto is appended.
func useMCPStub(t *testing.T, stdout string, code int, stderr string) *mcpStub {
	t.Helper()
	bin := buildMCPStubCLI(t)
	dir := t.TempDir()
	outPath := filepath.Join(dir, "stdout")
	if err := os.WriteFile(outPath, []byte(stdout), 0o600); err != nil {
		t.Fatal(err)
	}
	s := &mcpStub{argvPath: filepath.Join(dir, "argv.log"), blockDir: dir}
	t.Setenv("CLI_BIN", bin)
	t.Setenv("CROSSREF_MAILTO", "")
	t.Setenv("RETRACTIS_MCP_STUB_STDOUT", outPath)
	t.Setenv("RETRACTIS_MCP_STUB_STDERR", stderr)
	t.Setenv("RETRACTIS_MCP_STUB_EXIT", fmt.Sprint(code))
	t.Setenv("RETRACTIS_MCP_STUB_ARGV", s.argvPath)
	t.Setenv("RETRACTIS_MCP_STUB_BLOCK_ON", "")
	t.Setenv("RETRACTIS_MCP_STUB_BLOCK_DIR", dir)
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

// connectMCP connects the SDK client to the /mcp route of ts.
func connectMCP(t *testing.T, ts *httptest.Server) *mcp.ClientSession {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	client := mcp.NewClient(&mcp.Implementation{Name: "retractis-test", Version: "1"}, nil)
	cs, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: ts.URL + "/mcp", MaxRetries: -1}, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs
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

// checkResult is the check_retraction envelope.
type checkResult struct {
	Notice string          `json:"notice"`
	Status string          `json:"status"`
	Data   json.RawMessage `json:"data"`
}

func callCheck(t *testing.T, cs *mcp.ClientSession, id string) (checkResult, string) {
	t.Helper()
	text, isErr := callTool(t, cs, "check_retraction", map[string]any{"identifier": id})
	if isErr {
		t.Fatalf("check_retraction %q: isError, text %q", id, text)
	}
	var res checkResult
	if err := json.Unmarshal([]byte(text), &res); err != nil {
		t.Fatalf("check_retraction %q: result is not the JSON envelope: %v (%.300q)", id, err, text)
	}
	return res, text
}

// searchResult is the search_works envelope.
type searchResult struct {
	Notice    string `json:"notice"`
	Status    string `json:"status"`
	Total     int    `json:"total"`
	Returned  int    `json:"returned"`
	Requested int    `json:"requested"`
	Truncated bool   `json:"truncated"`
	Results   []struct {
		DOI     string `json:"doi"`
		Title   string `json:"title"`
		Type    string `json:"type"`
		Year    *int   `json:"year"`
		Journal string `json:"journal"`
		CitedBy int    `json:"cited_by"`
	} `json:"results"`
}

func callSearch(t *testing.T, cs *mcp.ClientSession, args map[string]any) (searchResult, string) {
	t.Helper()
	text, isErr := callTool(t, cs, "search_works", args)
	if isErr {
		t.Fatalf("search_works %.80v: isError, text %q", args, text)
	}
	var res searchResult
	if err := json.Unmarshal([]byte(text), &res); err != nil {
		t.Fatalf("search_works: result is not the JSON envelope: %v (%.300q)", err, text)
	}
	return res, text
}

// The notice sentences and the --select value, written out here rather than
// taken from mcp.go so a change to either side fails a test.
const (
	wantNoticeRetracted    = "🚩 RETRACTED — Crossref records a retraction notice for this paper. The date and notice link are in data. The record does not give the reason."
	wantNoticeNotRetracted = "ℹ️ NO RETRACTION FOUND — no retraction notice was found for this identifier. This is not proof that the paper is sound or that no concern exists."
	wantNoticeNotFound     = "ℹ️ NOT FOUND — Crossref has no record for this identifier, so no retraction status could be determined. This does not mean the paper is fine."
	wantNoticeConcern      = "⚠️ EXPRESSION OF CONCERN — Crossref records an expression of concern for this paper, not a retraction."
	wantNoticeNone         = "ℹ️ NO RECORDS — no work matched this query. Fewer or different words may match. Absence of results is not evidence that nothing exists."

	wantSelect = "DOI,title,type,issued,container-title,is-referenced-by-count"
)

// Fixtures in the shapes measured on the live server (2026-12-01). The CLI
// prints indented JSON; the envelope must carry it compacted.
const (
	fixtureRetracted = `{
  "input": "10.1538/expanim.54.1",
  "doi": "10.1538/expanim.54.1",
  "title": "Example retracted paper",
  "published": "2005-01-25",
  "retracted": true,
  "expression_of_concern": false,
  "update_type": "retraction",
  "date": "2019-03-14",
  "source": "crossref-updated-by",
  "notice_doi": "10.1538/expanim.54.1-retraction",
  "notice_url": "https://doi.org/10.1538/expanim.54.1-retraction",
  "signals": ["crossref-update:retraction"]
}
`
	fixtureClean = `{"input":"10.1038/nature12373","doi":"10.1038/nature12373","title":"Nanometre-scale thermometry in a living cell","published":"2013-07-31","retracted":false,"expression_of_concern":false}` + "\n"

	fixtureConcern = `{"input":"10.1/eoc","doi":"10.1/eoc","retracted":false,"expression_of_concern":true,"update_type":"expression_of_concern","concern_date":"2021-05-06","concern_notice_doi":"10.1/eoc.n"}` + "\n"

	// upstream404 is the raw upstream text a not-found verdict carries. It
	// must never reach the client.
	upstream404     = "UPSTREAM-404-Resource-not-found"
	fixtureNotFound = `{"input":"10.9999/doesnotexist","retracted":false,"error":"GET /works/10.9999/doesnotexist returned HTTP 404: ` + upstream404 + `"}` + "\n"

	upstream503         = "UPSTREAM-503-Service-unavailable"
	fixtureLookupFailed = `{"input":"10.1038/nature12373","retracted":false,"error":"GET /works/10.1038/nature12373 returned HTTP 503: ` + upstream503 + `"}` + "\n"
)

// searchFixture builds the CLI's works search output (the measured shape)
// with the given items and total-results.
func searchFixture(total int, items ...string) string {
	return `{"meta":{"source":"live"},"results":{"status":"ok","message-type":"work-list","message":{"facets":{},"total-results":` +
		fmt.Sprint(total) + `,"items":[` + strings.Join(items, ",") + `],"items-per-page":` + fmt.Sprint(len(items)) +
		`,"query":{"start-index":0,"search-terms":"x"}}}}` + "\n"
}

// searchItem is one plain item.
func searchItem(i int, title string) string {
	return fmt.Sprintf(`{"DOI":"10.5555\/item.%d","title":[%q],"type":"journal-article","issued":{"date-parts":[[2020,1]]},"container-title":["J"],"is-referenced-by-count":%d}`, i, title, i)
}

// T1: exactly the two tools, read-only, with the right required fields.
func TestMCPListsTwoReadOnlyTools(t *testing.T) {
	useMCPStub(t, fixtureClean, 0, "")
	cs := connectMCP(t, serveTest(t))
	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("tools/list: %v", err)
	}
	wantRequired := map[string][]string{
		"check_retraction": {"identifier"},
		"search_works":     {"query"},
	}
	if len(res.Tools) != len(wantRequired) {
		t.Fatalf("got %d tools, want %d", len(res.Tools), len(wantRequired))
	}
	for _, tool := range res.Tools {
		want, ok := wantRequired[tool.Name]
		if !ok {
			t.Errorf("unexpected tool %q", tool.Name)
			continue
		}
		a := tool.Annotations
		switch {
		case a == nil:
			t.Errorf("%s: no annotations", tool.Name)
		case !a.ReadOnlyHint, !a.IdempotentHint:
			t.Errorf("%s: readOnlyHint=%v idempotentHint=%v, want both true", tool.Name, a.ReadOnlyHint, a.IdempotentHint)
		case a.OpenWorldHint == nil || !*a.OpenWorldHint:
			t.Errorf("%s: openWorldHint is not true", tool.Name)
		case a.DestructiveHint == nil || *a.DestructiveHint:
			t.Errorf("%s: destructiveHint is not false", tool.Name)
		}
		if tool.OutputSchema != nil {
			t.Errorf("%s: has an outputSchema; the result must not be duplicated as structuredContent", tool.Name)
		}
		b, err := json.Marshal(tool.InputSchema)
		if err != nil {
			t.Fatalf("%s: marshal schema: %v", tool.Name, err)
		}
		var schema struct {
			Required   []string                   `json:"required"`
			Properties map[string]json.RawMessage `json:"properties"`
		}
		if err := json.Unmarshal(b, &schema); err != nil {
			t.Fatalf("%s: read schema: %v", tool.Name, err)
		}
		got := append([]string(nil), schema.Required...)
		sort.Strings(got)
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: required = %v, want %v", tool.Name, schema.Required, want)
		}
		if tool.Name == "search_works" {
			if _, ok := schema.Properties["limit"]; !ok {
				t.Errorf("search_works: no limit property in %s", b)
			}
		}
	}
}

// The descriptions carry the measured facts Claude must know.
func TestMCPToolDescriptions(t *testing.T) {
	useMCPStub(t, fixtureClean, 0, "")
	cs := connectMCP(t, serveTest(t))
	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]string{
		"check_retraction": {"DOI", "numeric PMID", "about a second", "Crossref", "not proof the paper is fine", `"notice"`, "server busy, retry shortly", "a few seconds"},
		"search_works":     {"free text", "up to 100", "doi, title, type, year, journal, cited_by", "relevance order", `"total"`, `"type"`, "usually partial", `"notice"`, "PARTIAL LIST", "RESULTS CUT", "check_retraction", "server busy, retry shortly", "a few seconds"},
	}
	for _, tool := range res.Tools {
		for _, w := range want[tool.Name] {
			if !strings.Contains(tool.Description, w) {
				t.Errorf("%s description does not contain %q: %q", tool.Name, w, tool.Description)
			}
		}
	}
}

// T2: each tool runs exactly the argv the spec names, with the trimmed input.
func TestMCPArgv(t *testing.T) {
	if mcpSearchSelect != wantSelect {
		t.Fatalf("mcpSearchSelect = %q, want %q", mcpSearchSelect, wantSelect)
	}
	if mcpDefaultLimit != 25 || mcpMaxLimit != 100 {
		t.Fatalf("limits default=%d max=%d, want 25 and 100", mcpDefaultLimit, mcpMaxLimit)
	}
	t.Run("check", func(t *testing.T) {
		stub := useMCPStub(t, fixtureClean, 0, "")
		cs := connectMCP(t, serveTest(t))
		callCheck(t, cs, "  10.1038/nature12373  ")
		if got, want := stub.lastArgv(t), []string{"check", "10.1038/nature12373", "--json"}; !reflect.DeepEqual(got, want) {
			t.Errorf("argv = %q, want %q", got, want)
		}
		if n := stub.count(t); n != 1 {
			t.Errorf("runs = %d, want 1", n)
		}
	})
	t.Run("search default limit", func(t *testing.T) {
		stub := useMCPStub(t, searchFixture(1, searchItem(1, "a")), 0, "")
		cs := connectMCP(t, serveTest(t))
		res, _ := callSearch(t, cs, map[string]any{"query": " sleep stress "})
		want := []string{"works", "search", "--query", "sleep stress", "--rows", "25", "--select", wantSelect, "--json"}
		if got := stub.lastArgv(t); !reflect.DeepEqual(got, want) {
			t.Errorf("argv = %q, want %q", got, want)
		}
		if res.Requested != 25 {
			t.Errorf("requested = %d, want 25", res.Requested)
		}
	})
	t.Run("search limit 0 is the default", func(t *testing.T) {
		stub := useMCPStub(t, searchFixture(1, searchItem(1, "a")), 0, "")
		cs := connectMCP(t, serveTest(t))
		callSearch(t, cs, map[string]any{"query": "sleep", "limit": 0})
		if got := stub.lastArgv(t); len(got) < 6 || got[5] != "25" {
			t.Errorf("argv = %q, want --rows 25", got)
		}
	})
	for _, limit := range []int{1, 7, 100} {
		t.Run(fmt.Sprintf("search limit %d", limit), func(t *testing.T) {
			stub := useMCPStub(t, searchFixture(1, searchItem(1, "a")), 0, "")
			cs := connectMCP(t, serveTest(t))
			res, _ := callSearch(t, cs, map[string]any{"query": "sleep", "limit": limit})
			want := []string{"works", "search", "--query", "sleep", "--rows", fmt.Sprint(limit), "--select", wantSelect, "--json"}
			if got := stub.lastArgv(t); !reflect.DeepEqual(got, want) {
				t.Errorf("argv = %q, want %q", got, want)
			}
			if res.Requested != limit {
				t.Errorf("requested = %d, want %d", res.Requested, limit)
			}
		})
	}
}

// T3: a retracted verdict: status retracted, the exact notice, the CLI JSON
// compacted in data, notice first, emoji as UTF-8.
func TestMCPCheckRetracted(t *testing.T) {
	useMCPStub(t, fixtureRetracted, 0, "")
	cs := connectMCP(t, serveTest(t))
	res, text := callCheck(t, cs, "10.1538/expanim.54.1")
	if res.Status != "retracted" {
		t.Errorf("status = %q, want retracted", res.Status)
	}
	if res.Notice != wantNoticeRetracted {
		t.Errorf("notice = %q, want %q", res.Notice, wantNoticeRetracted)
	}
	var data map[string]any
	if err := json.Unmarshal(res.Data, &data); err != nil {
		t.Fatalf("data: %v", err)
	}
	if data["notice_doi"] != "10.1538/expanim.54.1-retraction" {
		t.Errorf("data.notice_doi = %v", data["notice_doi"])
	}
	var compact bytes.Buffer
	_ = json.Compact(&compact, []byte(fixtureRetracted))
	if string(res.Data) != compact.String() {
		t.Errorf("data = %s, want the CLI JSON compacted %s", res.Data, compact.String())
	}
	if !strings.HasPrefix(text, `{"notice":`) {
		t.Errorf("result does not start with {\"notice\": %.120q", text)
	}
	if !strings.HasSuffix(text, `,"status":"retracted","data":`+compact.String()+`}`) {
		t.Errorf("key order is not notice, status, data: %.300q", text)
	}
	if !strings.Contains(text, "🚩") || strings.Contains(text, `\u`) {
		t.Errorf("emoji or dash escaped instead of UTF-8: %.200q", text)
	}
	if strings.Contains(text, "\n") {
		t.Errorf("result is not compact JSON: %.200q", text)
	}
}

// T4: a clean verdict: status not_retracted and its exact notice.
func TestMCPCheckNotRetracted(t *testing.T) {
	useMCPStub(t, fixtureClean, 0, "")
	cs := connectMCP(t, serveTest(t))
	res, _ := callCheck(t, cs, "10.1038/nature12373")
	if res.Status != "not_retracted" || res.Notice != wantNoticeNotRetracted {
		t.Errorf("status %q notice %q, want not_retracted %q", res.Status, res.Notice, wantNoticeNotRetracted)
	}
}

// The CLI reports an expression of concern in its own field
// (expression_of_concern, see index.html verdictBadges and
// tools/concern_state_test.js); without a retraction that is status concern.
func TestMCPCheckConcern(t *testing.T) {
	t.Run("concern only", func(t *testing.T) {
		useMCPStub(t, fixtureConcern, 0, "")
		cs := connectMCP(t, serveTest(t))
		res, _ := callCheck(t, cs, "10.1234/eoc")
		if res.Status != "concern" || res.Notice != wantNoticeConcern {
			t.Errorf("status %q notice %q, want concern %q", res.Status, res.Notice, wantNoticeConcern)
		}
	})
	t.Run("retracted and concern is retracted", func(t *testing.T) {
		useMCPStub(t, `{"input":"10.1/x","retracted":true,"expression_of_concern":true}`, 0, "")
		cs := connectMCP(t, serveTest(t))
		res, _ := callCheck(t, cs, "10.1234/x")
		if res.Status != "retracted" {
			t.Errorf("status %q, want retracted", res.Status)
		}
	})
}

// T5: a not-found verdict is a normal result with status not_found, never
// the upstream text. Exit 1 is the current CLI; exit 0 is the CLI pinned
// before 2026-11, which only checkLookup's cliVerdictError catches.
func TestMCPCheckNotFound(t *testing.T) {
	for _, c := range []struct {
		name, out string
		code      int
		id        string
	}{
		{"exit 1", fixtureNotFound, 1, "10.9999/doesnotexist"},
		{"exit 0", fixtureNotFound, 0, "10.9999/doesnotexist"},
		{"PMID without a DOI", `{"input":"12345678","retracted":false,"error":"no DOI found for PMID 12345678"}`, 1, "12345678"},
	} {
		t.Run(c.name, func(t *testing.T) {
			useMCPStub(t, c.out, c.code, "")
			cs := connectMCP(t, serveTest(t))
			var res checkResult
			var text string
			captureLog(t, func() { res, text = callCheck(t, cs, " "+c.id+" ") })
			if res.Status != "not_found" || res.Notice != wantNoticeNotFound {
				t.Errorf("status %q notice %q, want not_found %q", res.Status, res.Notice, wantNoticeNotFound)
			}
			if want := `{"identifier":"` + c.id + `"}`; string(res.Data) != want {
				t.Errorf("data = %s, want %s", res.Data, want)
			}
			for _, leak := range []string{upstream404, "HTTP 404", "no DOI found", "retracted\":false"} {
				if strings.Contains(text, leak) {
					t.Errorf("result carries upstream text %q: %s", leak, text)
				}
			}
		})
	}
}

// T6: a failed lookup is a tool error with the fixed message; neither stderr
// nor the upstream text reaches the client. A crash without a verdict is the
// generic upstream error, for both tools.
func TestMCPLookupErrors(t *testing.T) {
	t.Run("lookup failed", func(t *testing.T) {
		useMCPStub(t, fixtureLookupFailed, 1, "SECRET-STDERR upstream said something private")
		cs := connectMCP(t, serveTest(t))
		var text string
		logged := captureLog(t, func() {
			text = callErr(t, cs, "check_retraction", map[string]any{"identifier": "10.1038/nature12373"})
		})
		if text != msgCLILookupFailed {
			t.Errorf("error %q, want %q", text, msgCLILookupFailed)
		}
		for _, leak := range []string{"SECRET-STDERR", upstream503, "HTTP 503"} {
			if strings.Contains(text, leak) {
				t.Errorf("tool error carries %q: %q", leak, text)
			}
		}
		if !strings.Contains(logged, "SECRET-STDERR") {
			t.Errorf("stderr is not in the log:\n%s", logged)
		}
	})
	for _, tool := range []struct {
		name string
		args map[string]any
	}{
		{"check_retraction", map[string]any{"identifier": "10.1038/nature12373"}},
		{"search_works", map[string]any{"query": "sleep"}},
	} {
		t.Run("crash "+tool.name, func(t *testing.T) {
			useMCPStub(t, "panic: SECRET-STDOUT\n", 2, "SECRET-STDERR goroutine 1")
			cs := connectMCP(t, serveTest(t))
			var text string
			logged := captureLog(t, func() { text = callErr(t, cs, tool.name, tool.args) })
			if text != "upstream data source failed, try again later" {
				t.Errorf("error %q, want \"upstream data source failed, try again later\"", text)
			}
			if !strings.Contains(logged, "CLI error: exit status 2") {
				t.Errorf("the real error is not in the log:\n%s", logged)
			}
		})
	}
	t.Run("search lookup failed", func(t *testing.T) {
		useMCPStub(t, `{"error":"GET /works returned HTTP 503: `+upstream503+`"}`, 1, "")
		cs := connectMCP(t, serveTest(t))
		var text string
		captureLog(t, func() { text = callErr(t, cs, "search_works", map[string]any{"query": "sleep"}) })
		if text != msgCLILookupFailed {
			t.Errorf("error %q, want %q", text, msgCLILookupFailed)
		}
	})
	t.Run("search not found is unexpected", func(t *testing.T) {
		useMCPStub(t, `{"error":"GET /works returned HTTP 404: `+upstream404+`"}`, 1, "")
		cs := connectMCP(t, serveTest(t))
		var text string
		captureLog(t, func() { text = callErr(t, cs, "search_works", map[string]any{"query": "sleep"}) })
		if text != "unexpected data" {
			t.Errorf("error %q, want \"unexpected data\"", text)
		}
	})
}

// The error mapping for what cannot be produced through a stub: a stopped
// request and a full shared CLI semaphore.
func TestMCPCLIErrorMapping(t *testing.T) {
	cases := []struct {
		err  error
		want string
	}{
		{errCLIBusy, "server busy, retry shortly"},
		{context.Canceled, "request stopped, try again"},
		{context.DeadlineExceeded, "request stopped, try again"},
		{fmt.Errorf("wrapped: %w", context.Canceled), "request stopped, try again"},
		{errCLILookupFailed, msgCLILookupFailed},
		{errCLINotFound, "unexpected data"},
		{errors.New("CLI error: exit status 1 SECRET"), "upstream data source failed, try again later"},
	}
	for _, c := range cases {
		var got error
		captureLog(t, func() { got = mcpCLIError(context.Background(), c.err) })
		if got == nil || got.Error() != c.want {
			t.Errorf("mcpCLIError(%v) = %v, want %q", c.err, got, c.want)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var got error
	captureLog(t, func() { got = mcpCLIError(ctx, errors.New("CLI error: signal: killed")) })
	if got == nil || got.Error() != "request stopped, try again" {
		t.Errorf("with a cancelled request: %v, want \"request stopped, try again\"", got)
	}
}

// T7: invalid input is a tool error with the exact message, and no CLI runs.
// The accepted forms and the 200-rune query are the positive controls.
func TestMCPInvalidInputStartsNoProcess(t *testing.T) {
	stub := useMCPStub(t, fixtureClean, 0, "")
	cs := connectMCP(t, serveTest(t))
	const (
		idMsg    = "identifier must be 1 to 200 characters and must not start with '-'"
		idShape  = "identifier must be a DOI such as 10.1038/nature12373 or a numeric PMID"
		qMsg     = "query must be 1 to 200 characters and must not start with '-'"
		limitMsg = "limit must be between 1 and 100"
	)
	cases := []struct {
		tool string
		args map[string]any
		want string
	}{
		{"check_retraction", map[string]any{"identifier": ""}, idMsg},
		{"check_retraction", map[string]any{"identifier": "   "}, idMsg},
		{"check_retraction", map[string]any{"identifier": "-x"}, idMsg},
		{"check_retraction", map[string]any{"identifier": " --help"}, idMsg},
		{"check_retraction", map[string]any{"identifier": "10.1038/" + strings.Repeat("é", 193)}, idMsg},
		{"check_retraction", map[string]any{"identifier": "hello world"}, idShape},
		{"check_retraction", map[string]any{"identifier": "10.1038"}, idShape},
		{"check_retraction", map[string]any{"identifier": "10.1038/"}, idShape},
		{"check_retraction", map[string]any{"identifier": "10.1038/a b"}, idShape},
		{"check_retraction", map[string]any{"identifier": "1234567890"}, idShape},
		{"check_retraction", map[string]any{"identifier": "PMID12345"}, idShape},
		{"search_works", map[string]any{"query": ""}, qMsg},
		{"search_works", map[string]any{"query": "   "}, qMsg},
		{"search_works", map[string]any{"query": "-x"}, qMsg},
		{"search_works", map[string]any{"query": strings.Repeat("é", 201)}, qMsg},
		{"search_works", map[string]any{"query": "sleep", "limit": 101}, limitMsg},
		{"search_works", map[string]any{"query": "sleep", "limit": -1}, limitMsg},
	}
	for _, c := range cases {
		if got := callErr(t, cs, c.tool, c.args); got != c.want {
			t.Errorf("%s %.60v: error %q, want %q", c.tool, c.args, got, c.want)
		}
	}
	if n := stub.count(t); n != 0 {
		t.Fatalf("invalid input started %d CLI run(s), want 0", n)
	}

	// Positive controls: each accepted form runs the CLI once, unchanged.
	accepted := []string{
		"10.1038/nature12373",
		"doi:10.1038/nature12373",
		"DOI:10.1038/nature12373",
		"https://doi.org/10.1038/nature12373",
		"https://dx.doi.org/10.1038/nature12373",
		"http://doi.org/10.1038/nature12373",
		"12345678",
		"10.1038/" + strings.Repeat("é", 192),
	}
	for i, id := range accepted {
		callCheck(t, cs, id)
		if n := stub.count(t); n != i+1 {
			t.Fatalf("control %q: %d runs, want %d", id, n, i+1)
		}
		if got := stub.lastArgv(t); len(got) != 3 || got[1] != id {
			t.Errorf("control %q: argv %q", id, got)
		}
	}
}

func TestMCPSearchQuery200RunesRuns(t *testing.T) {
	stub := useMCPStub(t, searchFixture(1, searchItem(1, "a")), 0, "")
	cs := connectMCP(t, serveTest(t))
	q := strings.Repeat("é", 200)
	callSearch(t, cs, map[string]any{"query": q})
	if got := stub.lastArgv(t); len(got) < 4 || got[3] != q {
		t.Fatalf("a valid 200-rune query: argv %q", got)
	}
}

// T8: rows are flat, in the fixed field order, with markup stripped and
// entities decoded once; a missing or null year is omitted.
func TestMCPSearchMapping(t *testing.T) {
	out := searchFixture(4,
		`{"DOI":"10.1016\/j.physbeh.2025.115079","title":["Sleep &amp; <i>stress</i>"],"type":"journal-article","issued":{"date-parts":[[2025,11]]},"container-title":["Physiology &amp; Behavior"],"is-referenced-by-count":1}`,
		`{"DOI":"10.1\/b","title":["No date"],"type":"journal-article","container-title":["J"],"is-referenced-by-count":0}`,
		`{"DOI":"10.1\/c","title":["Null date"],"type":"journal-issue","issued":{"date-parts":[[null]]},"container-title":["J2","Other"],"is-referenced-by-count":3}`,
		`{"DOI":"10.1\/d","title":["No journal &lt;x&gt; &amp;amp;"],"type":"journal","issued":{"date-parts":[[1999]]},"is-referenced-by-count":5}`,
	)
	useMCPStub(t, out, 0, "")
	cs := connectMCP(t, serveTest(t))
	res, text := callSearch(t, cs, map[string]any{"query": "sleep"})
	for _, row := range []string{
		`{"doi":"10.1016/j.physbeh.2025.115079","title":"Sleep & stress","type":"journal-article","year":2025,"journal":"Physiology & Behavior","cited_by":1}`,
		`{"doi":"10.1/b","title":"No date","type":"journal-article","journal":"J","cited_by":0}`,
		`{"doi":"10.1/c","title":"Null date","type":"journal-issue","journal":"J2","cited_by":3}`,
		`{"doi":"10.1/d","title":"No journal <x> &amp;","type":"journal","year":1999,"journal":"","cited_by":5}`,
	} {
		if !strings.Contains(text, row) {
			t.Errorf("result does not contain the row %s\n%s", row, text)
		}
	}
	want := `{"notice":"✅ RESULT — all 4 matching works.","status":"ok","total":4,"returned":4,"requested":25,"truncated":false,"results":[`
	if !strings.HasPrefix(text, want) {
		t.Errorf("envelope head is not %s\n%.300s", want, text)
	}
	if res.Total != 4 || res.Returned != 4 || len(res.Results) != 4 {
		t.Errorf("total %d returned %d rows %d, want 4 4 4", res.Total, res.Returned, len(res.Results))
	}
	if strings.Contains(text, "\n") || strings.Contains(text, `\u`) {
		t.Errorf("result is not compact UTF-8 JSON: %.200q", text)
	}
}

// T9: no hit is a result with status none, not an error.
func TestMCPSearchNone(t *testing.T) {
	useMCPStub(t, searchFixture(0), 0, "")
	cs := connectMCP(t, serveTest(t))
	res, text := callSearch(t, cs, map[string]any{"query": "qqqzzzxxx"})
	if res.Status != "none" || res.Notice != wantNoticeNone {
		t.Errorf("status %q notice %q, want none %q", res.Status, res.Notice, wantNoticeNone)
	}
	if !strings.HasSuffix(text, `"total":0,"returned":0,"requested":25,"truncated":false,"results":[]}`) {
		t.Errorf("no-hit envelope tail: %s", text)
	}
}

// T10: fewer rows than matches is a PARTIAL LIST; all of them is a RESULT.
func TestMCPSearchPartialAndComplete(t *testing.T) {
	t.Run("partial", func(t *testing.T) {
		items := make([]string, 25)
		for i := range items {
			items[i] = searchItem(i, fmt.Sprintf("title %d", i))
		}
		useMCPStub(t, searchFixture(750045, items...), 0, "")
		cs := connectMCP(t, serveTest(t))
		res, _ := callSearch(t, cs, map[string]any{"query": "sleep"})
		want := "ℹ️ PARTIAL LIST — showing the first 25 of 750045 matching works in Crossref relevance order. The list is partial."
		if res.Status != "ok" || res.Notice != want {
			t.Errorf("status %q notice %q, want ok %q", res.Status, res.Notice, want)
		}
		if res.Total != 750045 || res.Returned != 25 || res.Requested != 25 || res.Truncated {
			t.Errorf("total %d returned %d requested %d truncated %v", res.Total, res.Returned, res.Requested, res.Truncated)
		}
	})
	t.Run("complete", func(t *testing.T) {
		useMCPStub(t, searchFixture(3, searchItem(1, "a"), searchItem(2, "b"), searchItem(3, "c")), 0, "")
		cs := connectMCP(t, serveTest(t))
		res, _ := callSearch(t, cs, map[string]any{"query": "sleep", "limit": 5})
		want := "✅ RESULT — all 3 matching works."
		if res.Status != "ok" || res.Notice != want {
			t.Errorf("status %q notice %q, want ok %q", res.Status, res.Notice, want)
		}
	})
}

// T12: output that is not JSON, or JSON without results.message, is a tool
// error; the body stays out of the result and out of the log.
func TestMCPSearchUnexpectedOutput(t *testing.T) {
	for _, out := range []string{
		"SECRET-GARBAGE this is not JSON\n",
		`{"meta":{"source":"live"},"results":{"status":"ok","SECRET-GARBAGE":1}}`,
		`{"SECRET-GARBAGE":true}`,
	} {
		useMCPStub(t, out, 0, "")
		cs := connectMCP(t, serveTest(t))
		var text string
		logged := captureLog(t, func() { text = callErr(t, cs, "search_works", map[string]any{"query": "sleep"}) })
		if text != "unexpected data" {
			t.Errorf("%.40q: error %q, want \"unexpected data\"", out, text)
		}
		if strings.Contains(logged, "SECRET-GARBAGE") {
			t.Errorf("the body reached the log:\n%s", logged)
		}
		if !strings.Contains(logged, fmt.Sprintf("mcp: unexpected data tool=search_works bytes=%d", len(out))) {
			t.Errorf("the log has no byte count bytes=%d:\n%s", len(out), logged)
		}
	}
	t.Run("check output not JSON", func(t *testing.T) {
		useMCPStub(t, "SECRET-GARBAGE\n", 0, "")
		cs := connectMCP(t, serveTest(t))
		var text string
		captureLog(t, func() {
			text = callErr(t, cs, "check_retraction", map[string]any{"identifier": "10.1038/nature12373"})
		})
		if text != "unexpected data" {
			t.Errorf("error %q, want \"unexpected data\"", text)
		}
	})
}

// T14: a browser POST from another origin is refused before the SDK.
func TestMCPCrossOriginPostIsRefused(t *testing.T) {
	useMCPStub(t, fixtureClean, 0, "")
	ts := serveTest(t)
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Origin", "https://evil.example")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("status %d, want 403", resp.StatusCode)
	}
}

// T15: the web routes answer exactly as they did before the refactor: status,
// every header and the body, through newMux. Written and run green BEFORE
// checkLookup was extracted, so it pins the old behaviour.
func TestWebRoutesUnchangedByMCP(t *testing.T) {
	jsonErr := func(msg string) string {
		b, _ := json.Marshal(map[string]string{"error": msg})
		return string(b) + "\n"
	}
	rawHeader := http.Header{"Content-Type": {"application/json"}}
	errHeader := http.Header{"Content-Type": {"application/json; charset=utf-8"}, "X-Content-Type-Options": {"nosniff"}}
	cases := []struct {
		name, path, req string
		out             string
		code            int
		wantStatus      int
		wantHeader      http.Header
		wantBody        string
		wantArgv        []string
	}{
		{"check ok", "/api/check", `{"doi":" 10.1038/nature12373 "}`, fixtureClean, 0, 200, rawHeader, fixtureClean,
			[]string{"check", "10.1038/nature12373", "--json"}},
		{"check retracted", "/api/check", `{"doi":"10.1538/expanim.54.1"}`, fixtureRetracted, 0, 200, rawHeader, fixtureRetracted,
			[]string{"check", "10.1538/expanim.54.1", "--json"}},
		{"check not found exit 1", "/api/check", `{"doi":"10.9999/doesnotexist"}`, fixtureNotFound, 1, 404, errHeader, jsonErr(msgCLINotFound),
			[]string{"check", "10.9999/doesnotexist", "--json"}},
		{"check not found exit 0", "/api/check", `{"doi":"10.9999/doesnotexist"}`, fixtureNotFound, 0, 404, errHeader, jsonErr(msgCLINotFound),
			[]string{"check", "10.9999/doesnotexist", "--json"}},
		{"check lookup failed", "/api/check", `{"doi":"10.1038/nature12373"}`, fixtureLookupFailed, 1, 502, errHeader, jsonErr(msgCLILookupFailed),
			[]string{"check", "10.1038/nature12373", "--json"}},
		{"check crash", "/api/check", `{"doi":"10.1038/nature12373"}`, "garbage\n", 3, 502, errHeader, jsonErr("CLI error: exit status 3"),
			[]string{"check", "10.1038/nature12373", "--json"}},
		{"check invalid", "/api/check", `{"doi":"-x"}`, fixtureClean, 0, 400, errHeader, jsonErr("doi must not start with '-'"), nil},
		{"search ok", "/api/search", `{"query":"aspirin"}`, searchFixture(1, searchItem(1, "a")), 0, 200, rawHeader, searchFixture(1, searchItem(1, "a")),
			[]string{"works", "search", "--query", "aspirin", "--rows", "10", "--json"}},
		{"search limit 25", "/api/search", `{"query":"aspirin","limit":25}`, "{}\n", 0, 200, rawHeader, "{}\n",
			[]string{"works", "search", "--query", "aspirin", "--rows", "25", "--json"}},
		{"search crash", "/api/search", `{"query":"aspirin"}`, "", 1, 502, errHeader, jsonErr("CLI error: exit status 1"),
			[]string{"works", "search", "--query", "aspirin", "--rows", "10", "--json"}},
		{"superseded ok", "/api/superseded", `{"doi":"10.1038/nature12373"}`, `{"items":[]}` + "\n", 0, 200, rawHeader, `{"items":[]}` + "\n",
			[]string{"superseded", "10.1038/nature12373", "--limit", "10", "--json"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			stub := useMCPStub(t, c.out, c.code, "SECRET-STDERR")
			req := httptest.NewRequest(http.MethodPost, c.path, strings.NewReader(c.req))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			captureLog(t, func() { newMux().ServeHTTP(rec, req) })
			if rec.Code != c.wantStatus {
				t.Errorf("status %d, want %d", rec.Code, c.wantStatus)
			}
			if !reflect.DeepEqual(rec.Header(), c.wantHeader) {
				t.Errorf("headers %v, want %v", rec.Header(), c.wantHeader)
			}
			if rec.Body.String() != c.wantBody {
				t.Errorf("body %q, want %q", rec.Body.String(), c.wantBody)
			}
			if got := stub.calls(t); c.wantArgv == nil && len(got) != 0 || c.wantArgv != nil && (len(got) != 1 || !reflect.DeepEqual(got[0], c.wantArgv)) {
				t.Errorf("CLI runs %q, want %q", got, c.wantArgv)
			}
		})
	}
}

// Anthropic's connector directory rejects texts that tell the model how to
// behave, so every text a client reads states facts only.
func TestMCPTextsStateFactsOnly(t *testing.T) {
	useMCPStub(t, fixtureClean, 0, "")
	cs := connectMCP(t, serveTest(t))
	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	texts := map[string]string{
		"instructions":         cs.InitializeResult().Instructions,
		"notice retracted":     mcpNoticeRetracted,
		"notice not retracted": mcpNoticeNotRetracted,
		"notice not found":     mcpNoticeNotFound,
		"notice concern":       mcpNoticeConcern,
		"notice none":          mcpNoticeNone,
	}
	for _, env := range []mcpSearchEnvelope{
		{Total: 9, Returned: 5},
		{Total: 9, Returned: 5, Truncated: true},
		{Total: 5, Returned: 5},
	} {
		_, notice := mcpSearchNotice(env)
		texts[notice] = notice
	}
	for _, tool := range res.Tools {
		texts[tool.Name] = tool.Description
	}
	banned := []string{"tell the user", "must be told", "follow it", "read the", "call again", "call check_retraction", "do not ", "try fewer", "try again", "try a "}
	for name, text := range texts {
		for _, b := range banned {
			if strings.Contains(strings.ToLower(text), b) {
				t.Errorf("%s contains the instruction %q: %q", name, b, text)
			}
		}
	}
}
