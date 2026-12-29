package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"log"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The /mcp endpoint lets Claude (claude.ai, the desktop app, the mobile apps)
// call two of the lookups the web page offers, as MCP tools. Same design as
// pubvera-recallis' and pubvera-devicera's mcp.go.
//
// Tools (both read-only: they only read Crossref through the child CLI and
// change nothing anywhere):
//
//   - check_retraction {identifier}: a DOI (10.xxxx/..., optionally with a
//     doi:, https://doi.org/ or https://dx.doi.org/ prefix) or a numeric PMID.
//     Runs `check <identifier> --json` through checkLookup, the same function
//     /api/check uses. Returns {notice, status, data}; status is retracted,
//     concern, not_retracted or not_found.
//   - search_works {query, limit}: runs `works search --query <q> --rows <N>
//     --select <mcpSearchSelect> --json` and returns flat rows (doi, title,
//     type, year, journal, cited_by) in {notice, status, total, returned,
//     requested, truncated, results}. limit: default 25, max 100.
//
// Every CLI run goes through runCLI: the same four shared slots (cliSem), the
// 120 s deadline, the --mailto for the Crossref polite pool, and the same log
// line, with stderr kept in the log.
//
// Cost (measured on the live server, 2026-12-01):
//
//   - check: 179 to 428 bytes of output, 0.5 to 0.6 s.
//   - works search WITHOUT --select: 215021 bytes for 25 rows, 839598 for 100
//     (about 8.6 KB a row). WITH mcpSearchSelect: 12805 bytes for 25 rows,
//     0.7 s. The CLI enforces no row maximum (--rows 100 returned 100); the
//     web ceiling of 25 is only the page's slider, so mcpMaxLimit is enforced
//     here.
//   - Crossref polite pool (headers measured with mailto set): single records
//     10 requests/s, list queries 3 requests/s, concurrency 3 for both. The web
//     page and /mcp share that pool.
//
// Why one slot and no token bucket: with mcpSlots = 1, /mcp has at most one
// Crossref request in flight at any time. A search takes about 0.7 s and a
// check about 0.5 s, so even back-to-back calls keep /mcp near or under 1.5
// list requests/s, below the 3/s list limit, and one of the 3 concurrent
// requests. Cloudflare already limits each IP to 20 requests per 10 s. A token
// bucket (golang.org/x/time/rate) would add a dependency and a second limit
// that one slot already implies, so there is none.
//
// Byte budget: a result is at most mcpResultBudget bytes, notice included.
// search_works drops rows from the end until it fits and says so in the
// notice (⚠️ RESULTS CUT) and in truncated. Extrapolated from the measured
// 12805 bytes per 25 selected rows, 100 rows of CLI output are about 51 KB
// (not measured), so the cut should only meet unusually long titles.
//
// Transport choices, all set in newMCPHandler:
//
//   - Stateless: no Mcp-Session-Id, no per-client state kept in memory. One
//     POST is one complete call, so a restart or a deploy loses nothing.
//   - JSONResponse: answers are application/json, not an event stream. Every
//     tool returns one result and never streams progress.
//   - MaxRequestBodyBytes: 64 KiB, like the /api endpoints; a call is a few
//     hundred bytes.
//
// Access control is NOT in this file: Caddy admits /mcp only from Anthropic's
// published egress range, 160.79.104.0/21. What this file adds, in the order a
// call meets them: input validation, one MCP run at a time (mcpSem), a byte
// budget per result, and cross-origin protection against browser requests.

// mcpSlots is how many MCP tool calls may run at once. One: see above. The run
// then also takes one of the four shared CLI slots in runCLI, so /mcp can never
// hold more than one of them and the web page keeps at least three.
const mcpSlots = 1

// mcpSem is the MCP slot. A call that finds it taken waits up to mcpSlotWait
// (a judgement, like cliSlotWait; a var so tests can shorten it) and then
// fails as busy.
var (
	mcpSem      = make(chan struct{}, mcpSlots)
	mcpSlotWait = 3 * time.Second
)

// search_works row limits. 0 or absent means the default.
const (
	mcpDefaultLimit = 25
	mcpMaxLimit     = 100
)

// mcpResultBudget caps the bytes of one tool result: the whole marshalled
// envelope, notice included.
const mcpResultBudget = 80000

// mcpSearchSelect is the --select search_works sends: the six Crossref fields
// its rows are built from. Measured: 25 rows went from 215021 to 12805 bytes.
const mcpSearchSelect = "DOI,title,type,issued,container-title,is-referenced-by-count"

// mcpMaxRunes is the longest identifier or query a tool accepts.
const mcpMaxRunes = 200

// The identifier shapes check_retraction accepts: a DOI with an optional
// doi: / doi.org prefix, or a PMID.
var (
	mcpDOIRe  = regexp.MustCompile(`(?i)^(?:doi:|https?://(?:dx\.)?doi\.org/)?10\.[0-9]{4,9}/\S+$`)
	mcpPMIDRe = regexp.MustCompile(`^[0-9]{1,9}$`)
)

// The fixed notices. Every successful result starts with one of them.
const (
	mcpNoticeRetracted    = "🚩 RETRACTED — Crossref records a retraction notice for this paper. The date and notice link are in data. The record does not give the reason."
	mcpNoticeNotRetracted = "ℹ️ NO RETRACTION FOUND — no retraction notice was found for this identifier. This is not proof that the paper is sound or that no concern exists."
	mcpNoticeNotFound     = "ℹ️ NOT FOUND — Crossref has no record for this identifier, so no retraction status could be determined. This does not mean the paper is fine."
	mcpNoticeConcern      = "⚠️ EXPRESSION OF CONCERN — Crossref records an expression of concern for this paper, not a retraction."
	mcpNoticeNone         = "ℹ️ NO RECORDS — no work matched this query. Fewer or different words may match. Absence of results is not evidence that nothing exists."
)

// mcpInstructions is sent to the client at initialize.
const mcpInstructions = "Retractis checks whether research papers have been retracted, from their Crossref records, and searches Crossref works. " +
	"Every tool result starts with a notice field that states what the result does and does not show. " +
	"\"ℹ️ NO RETRACTION FOUND\" and \"ℹ️ NOT FOUND\" are not proof that a paper is sound. " +
	"\"⚠️ RESULTS CUT\" or \"ℹ️ PARTIAL LIST\" means the list is incomplete. " +
	"The error \"server busy, retry shortly\" means that another request is running; a call a few seconds later can succeed."

// mcpBusyRule ends every tool description. Descriptions, instructions and
// notices state facts and never tell the model how to behave: Anthropic's
// connector directory rejects texts that do.
const mcpBusyRule = "The error \"server busy, retry shortly\" means that another request is running; a call a few seconds later can succeed."

const (
	mcpCheckDescription = "Check whether one paper has been retracted, from its Crossref record. " +
		"Accepts a DOI (10.xxxx/..., optionally with a doi:, https://doi.org/ or https://dx.doi.org/ prefix) or a numeric PMID. " +
		"Returns notice, status and data: status is retracted, concern (an expression of concern, not a retraction), not_retracted or not_found; " +
		"data is the checker's record (retracted, expression_of_concern, update_type, date, notice_doi, notice_url, published, signals). " +
		"Answers in about a second; reads Crossref. " +
		"A not-found identifier is not proof the paper is fine, and no retraction found is not proof the paper is sound. " +
		"The \"notice\" field states what the result means. " + mcpBusyRule
	mcpSearchDescription = "Search Crossref works by free text. " +
		"Returns up to 100 flat rows (doi, title, type, year, journal, cited_by) in Crossref relevance order, with notice, status, total, returned, requested and truncated. " +
		"limit: default 25, max 100. " +
		"The \"total\" field is the number of matching works in Crossref, not the rows returned, so the list is usually partial. " +
		"Results can include journal or issue records, not only articles (see \"type\"). " +
		"Rows carry no retraction status; check_retraction returns it for a doi. " +
		"The \"notice\" field says PARTIAL LIST or RESULTS CUT when the list is partial. " +
		mcpBusyRule
)

// Tool inputs. The jsonschema tags become the field descriptions Claude
// reads; a field without omitempty is required in the generated schema.

type mcpCheckInput struct {
	Identifier string `json:"identifier" jsonschema:"a DOI such as 10.1038/nature12373 (a doi:, https://doi.org/ or https://dx.doi.org/ prefix is accepted) or a numeric PMID such as 12345678; 1 to 200 characters"`
}

type mcpSearchInput struct {
	Query string `json:"query" jsonschema:"free text to search Crossref works for, for example sleep deprivation memory; 1 to 200 characters, not starting with '-'"`
	Limit int    `json:"limit,omitempty" jsonschema:"rows to return, 1 to 100, default 25"`
}

// readOnlyTool marks a tool as reading only. OpenWorldHint is true: the tools
// reach Crossref. DestructiveHint is set to false explicitly, because MCP reads
// a missing destructiveHint as true.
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

// newMCPServer builds the MCP server with its two tools. One server serves
// every request: the handler is stateless and the tools keep no state.
func newMCPServer() *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{
		Name:    "retractis",
		Title:   "Retractis",
		Version: version,
	}, &mcp.ServerOptions{Instructions: mcpInstructions})

	mcp.AddTool(s, readOnlyTool("check_retraction", "Check a paper for retraction", mcpCheckDescription), mcpCheck)
	mcp.AddTool(s, readOnlyTool("search_works", "Search Crossref works", mcpSearchDescription), mcpSearch)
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
// as a flag by the CLI's flag parser, so it is refused here.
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

// mcpLimitArg turns the limit search_works was given into the --rows it sends.
func mcpLimitArg(limit int) (int, error) {
	if limit == 0 {
		return mcpDefaultLimit, nil
	}
	if limit < 0 || limit > mcpMaxLimit {
		return 0, fmt.Errorf("limit must be between 1 and %d", mcpMaxLimit)
	}
	return limit, nil
}

// Tool error messages. runCLI's own errors are never passed on: they are
// written for the log and can carry upstream text.
var (
	errMCPBusy       = errors.New("server busy, retry shortly")
	errMCPStopped    = errors.New("request stopped, try again")
	errMCPUpstream   = errors.New("upstream data source failed, try again later")
	errMCPUnexpected = errors.New("unexpected data")
	errMCPTooLarge   = errors.New("result too large")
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
		return errCLIBusy
	case <-ctx.Done():
		return ctx.Err()
	}
}

func mcpRelease() { <-mcpSem }

// mcpCLIError is the short message a tool error carries for a failed run.
// errCLINotFound only reaches it from search_works; check_retraction turns it
// into status not_found before.
func mcpCLIError(ctx context.Context, err error) error {
	switch {
	case errors.Is(err, errCLIBusy):
		return errMCPBusy
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded), ctx.Err() != nil:
		return errMCPStopped
	case errors.Is(err, errCLILookupFailed):
		return errCLILookupFailed
	case errors.Is(err, errCLINotFound):
		return errMCPUnexpected
	default:
		log.Print(err)
		return errMCPUpstream
	}
}

// mcpText wraps a result text as the tool result.
func mcpText(text string) *mcp.CallToolResult {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}
}

// mcpMarshal writes v as compact JSON. The emoji and the dash stay UTF-8
// characters, and SetEscapeHTML(false) keeps "&", "<" and ">" in titles as
// they are instead of & and friends.
func mcpMarshal(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// ------ check_retraction ------

// mcpCheckEnvelope is what check_retraction returns. The field order is the
// JSON key order, so "notice" is the first thing the model reads.
type mcpCheckEnvelope struct {
	Notice string          `json:"notice"`
	Status string          `json:"status"`
	Data   json.RawMessage `json:"data"`
}

func mcpCheck(ctx context.Context, _ *mcp.CallToolRequest, in mcpCheckInput) (*mcp.CallToolResult, any, error) {
	id, err := mcpTextArg("identifier", in.Identifier)
	if err != nil {
		return nil, nil, err
	}
	if !mcpDOIRe.MatchString(id) && !mcpPMIDRe.MatchString(id) {
		return nil, nil, errors.New("identifier must be a DOI such as 10.1038/nature12373 or a numeric PMID")
	}
	if err := mcpAcquire(ctx); err != nil {
		log.Printf("mcp: busy tool=check_retraction err=%v", err)
		return nil, nil, mcpCLIError(ctx, err)
	}
	defer mcpRelease()

	out, err := checkLookup(ctx, id)
	var env mcpCheckEnvelope
	switch {
	case errors.Is(err, errCLINotFound):
		data, merr := mcpMarshal(struct {
			Identifier string `json:"identifier"`
		}{id})
		if merr != nil {
			return nil, nil, errMCPUnexpected
		}
		env = mcpCheckEnvelope{Notice: mcpNoticeNotFound, Status: "not_found", Data: data}
	case err != nil:
		return nil, nil, mcpCLIError(ctx, err)
	default:
		env, err = mcpCheckVerdict(out)
		if err != nil {
			log.Printf("mcp: unexpected data tool=check_retraction bytes=%d", len(out))
			return nil, nil, errMCPUnexpected
		}
	}
	b, err := mcpMarshal(env)
	if err != nil {
		return nil, nil, errMCPUnexpected
	}
	if len(b) > mcpResultBudget {
		log.Printf("mcp: too large tool=check_retraction bytes=%d", len(b))
		return nil, nil, errMCPTooLarge
	}
	return mcpText(string(b)), nil, nil
}

// mcpCheckVerdict builds the envelope from the CLI's verdict, a JSON object.
// The status follows the CLI's own two fields, which can both be true
// (index.html verdictBadges): retracted wins over an expression of concern.
func mcpCheckVerdict(out []byte) (mcpCheckEnvelope, error) {
	var data bytes.Buffer
	if err := json.Compact(&data, out); err != nil {
		return mcpCheckEnvelope{}, err
	}
	var v struct {
		Retracted bool `json:"retracted"`
		Concern   bool `json:"expression_of_concern"`
	}
	if !bytes.HasPrefix(data.Bytes(), []byte("{")) {
		return mcpCheckEnvelope{}, errors.New("not a JSON object")
	}
	if err := json.Unmarshal(data.Bytes(), &v); err != nil {
		return mcpCheckEnvelope{}, err
	}
	env := mcpCheckEnvelope{Notice: mcpNoticeNotRetracted, Status: "not_retracted", Data: data.Bytes()}
	switch {
	case v.Retracted:
		env.Notice, env.Status = mcpNoticeRetracted, "retracted"
	case v.Concern:
		env.Notice, env.Status = mcpNoticeConcern, "concern"
	}
	return env, nil
}

// ------ search_works ------

// mcpSearchEnvelope is what search_works returns, in this key order.
type mcpSearchEnvelope struct {
	Notice    string       `json:"notice"`
	Status    string       `json:"status"`
	Total     int          `json:"total"`
	Returned  int          `json:"returned"`
	Requested int          `json:"requested"`
	Truncated bool         `json:"truncated"`
	Results   []mcpWorkRow `json:"results"`
}

// mcpWorkRow is one flat search row, in this key order.
type mcpWorkRow struct {
	DOI     string `json:"doi"`
	Title   string `json:"title"`
	Type    string `json:"type"`
	Year    *int   `json:"year,omitempty"`
	Journal string `json:"journal"`
	CitedBy int    `json:"cited_by"`
}

// mcpSearchDoc is the part of the CLI's works search JSON the rows are built
// from: {"meta":...,"results":{"message":{"total-results":T,"items":[...]}}}.
type mcpSearchDoc struct {
	Results *struct {
		Message *struct {
			TotalResults *int `json:"total-results"`
			Items        []struct {
				DOI            string          `json:"DOI"`
				Title          []string        `json:"title"`
				Type           string          `json:"type"`
				Issued         json.RawMessage `json:"issued"`
				ContainerTitle []string        `json:"container-title"`
				CitedBy        int             `json:"is-referenced-by-count"`
			} `json:"items"`
		} `json:"message"`
	} `json:"results"`
}

func mcpSearch(ctx context.Context, _ *mcp.CallToolRequest, in mcpSearchInput) (*mcp.CallToolResult, any, error) {
	q, err := mcpTextArg("query", in.Query)
	if err != nil {
		return nil, nil, err
	}
	limit, err := mcpLimitArg(in.Limit)
	if err != nil {
		return nil, nil, err
	}
	if err := mcpAcquire(ctx); err != nil {
		log.Printf("mcp: busy tool=search_works err=%v", err)
		return nil, nil, mcpCLIError(ctx, err)
	}
	defer mcpRelease()

	out, err := runCLI(ctx, "works", "search",
		"--query", q,
		"--rows", strconv.Itoa(limit),
		"--select", mcpSearchSelect,
		"--json")
	if err != nil {
		return nil, nil, mcpCLIError(ctx, err)
	}
	text, err := mcpSearchText(out, limit)
	if err != nil {
		if errors.Is(err, errMCPTooLarge) {
			log.Printf("mcp: too large tool=search_works bytes=%d", len(out))
			return nil, nil, errMCPTooLarge
		}
		log.Printf("mcp: unexpected data tool=search_works bytes=%d", len(out))
		return nil, nil, errMCPUnexpected
	}
	return mcpText(text), nil, nil
}

// mcpTagRe matches one markup tag in a Crossref title (<i>, </sub>, ...).
var mcpTagRe = regexp.MustCompile(`<[^>]*>`)

// mcpPlain strips markup tags, then decodes HTML entities once: Crossref
// titles carry both ("Physiology &amp; Behavior", "<i>in vivo</i>").
func mcpPlain(s string) string {
	return html.UnescapeString(mcpTagRe.ReplaceAllString(s, ""))
}

// mcpYear is the first number of issued.date-parts[0], or nil when it is
// missing or null.
func mcpYear(issued json.RawMessage) *int {
	var v struct {
		DateParts [][]*int `json:"date-parts"`
	}
	if json.Unmarshal(issued, &v) != nil || len(v.DateParts) == 0 || len(v.DateParts[0]) == 0 || v.DateParts[0][0] == nil {
		return nil
	}
	y := *v.DateParts[0][0]
	return &y
}

func mcpFirst(s []string) string {
	if len(s) == 0 {
		return ""
	}
	return s[0]
}

// mcpSearchText turns the CLI's works search JSON into the compact envelope
// text, cut to mcpResultBudget from the end.
func mcpSearchText(out []byte, requested int) (string, error) {
	var doc mcpSearchDoc
	if err := json.Unmarshal(out, &doc); err != nil {
		return "", errMCPUnexpected
	}
	if doc.Results == nil || doc.Results.Message == nil || doc.Results.Message.TotalResults == nil {
		return "", errMCPUnexpected
	}
	msg := doc.Results.Message
	rows := make([]mcpWorkRow, 0, len(msg.Items))
	for _, it := range msg.Items {
		rows = append(rows, mcpWorkRow{
			DOI:     it.DOI,
			Title:   mcpPlain(mcpFirst(it.Title)),
			Type:    it.Type,
			Year:    mcpYear(it.Issued),
			Journal: mcpPlain(mcpFirst(it.ContainerTitle)),
			CitedBy: it.CitedBy,
		})
	}
	env := mcpSearchEnvelope{Total: *msg.TotalResults, Requested: requested}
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
// counts are set. Every number is written out, never a placeholder.
func mcpSearchNotice(env mcpSearchEnvelope) (status, notice string) {
	r, t := strconv.Itoa(env.Returned), strconv.Itoa(env.Total)
	switch {
	case env.Total == 0 || (env.Returned == 0 && !env.Truncated):
		return "none", mcpNoticeNone
	case env.Truncated:
		return "ok", "⚠️ RESULTS CUT — showing the first " + r + " of " + t + " matching works because the result was too large. The list is partial."
	case env.Returned < env.Total:
		return "ok", "ℹ️ PARTIAL LIST — showing the first " + r + " of " + t + " matching works in Crossref relevance order. The list is partial."
	default:
		return "ok", "✅ RESULT — all " + r + " matching works."
	}
}
