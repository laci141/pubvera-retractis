package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// T11: a result over the byte budget loses rows from the END until it fits;
// it says so in the notice and in truncated, and stays valid JSON.
func TestMCPSearchCutToTheByteBudget(t *testing.T) {
	if mcpResultBudget != 80000 {
		t.Fatalf("mcpResultBudget = %d, want 80000", mcpResultBudget)
	}
	const rows, titleBytes, total = 25, 5000, 750045
	items := make([]string, rows)
	for i := range items {
		items[i] = searchItem(i, fmt.Sprintf("%02d", i)+strings.Repeat("x", titleBytes))
	}
	useMCPStub(t, searchFixture(total, items...), 0, "")
	cs := connectMCP(t, serveTest(t))
	res, text := callSearch(t, cs, map[string]any{"query": "sleep"})

	if len(text) > mcpResultBudget {
		t.Fatalf("result is %d bytes, over the %d budget", len(text), mcpResultBudget)
	}
	if !json.Valid([]byte(text)) {
		t.Fatalf("result is not valid JSON")
	}
	if !res.Truncated || res.Returned >= rows || res.Returned != len(res.Results) || res.Returned == 0 {
		t.Fatalf("truncated %v returned %d rows %d, want a cut list", res.Truncated, res.Returned, len(res.Results))
	}
	want := fmt.Sprintf("⚠️ RESULTS CUT — showing the first %d of %d matching works because the result was too large. Tell the user the list is partial.", res.Returned, total)
	if res.Notice != want {
		t.Errorf("notice %q, want %q", res.Notice, want)
	}
	if !strings.HasPrefix(res.Notice, "⚠️ RESULTS CUT") {
		t.Errorf("notice does not start with the RESULTS CUT marker: %q", res.Notice)
	}
	// Cut from the end: the rows kept are the first ones, in order.
	for i, r := range res.Results {
		if r.DOI != fmt.Sprintf("10.5555/item.%d", i) {
			t.Fatalf("row %d is %s; rows must be cut from the end", i, r.DOI)
		}
	}
	// As many rows as fit: one more row would not have.
	if room := mcpResultBudget - len(text); room > titleBytes+200 {
		t.Errorf("%d bytes left under the budget, room for another row: cut too much", room)
	}
	if res.Requested != 25 || res.Total != total {
		t.Errorf("requested %d total %d", res.Requested, res.Total)
	}
}

// T13: one MCP run at a time. With one MCP call held inside the fake CLI, a
// second MCP call is refused as busy after a short wait, without starting a
// process, and the web /api/check is still served.
func TestMCPSemaphoreOneRun(t *testing.T) {
	if mcpSlots != 1 {
		t.Fatalf("mcpSlots = %d, want 1", mcpSlots)
	}
	if mcpSlotWait != 3*time.Second {
		t.Fatalf("mcpSlotWait = %v, want 3s", mcpSlotWait)
	}
	stub := useMCPStub(t, fixtureClean, 0, "")
	t.Setenv("RETRACTIS_MCP_STUB_BLOCK_ON", "10.1234/block-me")
	oldWait := mcpSlotWait
	mcpSlotWait = 100 * time.Millisecond
	t.Cleanup(func() { mcpSlotWait = oldWait })

	ts := serveTest(t)
	cs := connectMCP(t, ts)

	type result struct {
		text  string
		isErr bool
		err   error
	}
	first := make(chan result, 1)
	go func() {
		text, isErr, _, err := callToolErr(cs, "check_retraction", map[string]any{"identifier": "10.1234/block-me"})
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

	for _, c := range []struct {
		tool string
		args map[string]any
	}{
		{"check_retraction", map[string]any{"identifier": "10.1038/nature12373"}},
		{"search_works", map[string]any{"query": "sleep"}},
	} {
		if text := callErr(t, cs, c.tool, c.args); text != "server busy, retry shortly" {
			t.Errorf("second MCP call %s: error %q, want \"server busy, retry shortly\"", c.tool, text)
		}
	}
	if n := stub.count(t); n != 1 {
		t.Errorf("CLI runs with the MCP slot held: %d, want 1 (the blocked one)", n)
	}

	resp, err := http.Post(ts.URL+"/api/check", "application/json", strings.NewReader(`{"doi":"10.1038/nature12373"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("web /api/check with the MCP slot held: status %d, want 200", resp.StatusCode)
	}

	release()
	r := <-first
	if r.err != nil || r.isErr {
		t.Fatalf("first MCP call: err=%v isError=%v text=%q", r.err, r.isErr, r.text)
	}
	// block-me and the web call ran; the busy MCP calls did not.
	if n := stub.count(t); n != 2 {
		t.Errorf("CLI runs %d, want 2", n)
	}
}

// The MCP slot is taken before runCLI's shared slot, and a full shared
// semaphore is reported with the same busy message.
func TestMCPSharedCLISlotsFull(t *testing.T) {
	useMCPStub(t, fixtureClean, 0, "")
	useSemaphore(t, 1, 50*time.Millisecond)
	if err := cliSem.acquire(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cliSem.release)
	cs := connectMCP(t, serveTest(t))
	var text string
	captureLog(t, func() {
		text = callErr(t, cs, "check_retraction", map[string]any{"identifier": "10.1038/nature12373"})
	})
	if text != "server busy, retry shortly" {
		t.Errorf("error %q, want \"server busy, retry shortly\"", text)
	}
	if len(mcpSem) != 0 {
		t.Errorf("the MCP slot is still held after a busy call")
	}
}
