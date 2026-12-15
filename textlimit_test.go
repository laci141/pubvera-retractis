package main

import (
	"net/http"
	"strings"
	"testing"
)

// The /api handlers cap every free-text field at 500 characters (runes, after
// trimming) and answer 400 before any CLI process starts; a 502 would mean
// validation passed.
func TestAPITextLength(t *testing.T) {
	missingCLI(t)
	type ep struct {
		name  string
		path  string
		fn    func(http.ResponseWriter, *http.Request)
		field string
		mk    func(v string) string
	}
	eps := []ep{
		{"check", "/api/check", handleCheck, "doi", func(v string) string { return `{"doi":"` + v + `"}` }},
		{"search", "/api/search", handleSearch, "query", func(v string) string { return `{"query":"` + v + `"}` }},
		{"superseded", "/api/superseded", handleSuperseded, "doi", func(v string) string { return `{"doi":"10.1000/` + v + `"}` }},
	}
	for _, e := range eps {
		// superseded prepends "10.1000/" (8 characters), so shorten its filler.
		pad := 0
		if e.name == "superseded" {
			pad = len("10.1000/")
		}
		ok := e.mk(strings.Repeat("a", 500-pad))
		if rec := post(e.fn, e.path, ok); rec.Code == http.StatusBadRequest {
			t.Errorf("%s: 500 characters gave 400: %s", e.name, rec.Body.String())
		}
		accented := e.mk(strings.Repeat("á", 500-pad))
		if rec := post(e.fn, e.path, accented); rec.Code == http.StatusBadRequest {
			t.Errorf("%s: 500 accented characters (1000 bytes) gave 400: %s", e.name, rec.Body.String())
		}
		long := e.mk(strings.Repeat("a", 501-pad))
		rec := post(e.fn, e.path, long)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: 501 characters gave %d, want 400", e.name, rec.Code)
		}
		if !strings.Contains(rec.Body.String(), e.field+" is too long (max 500 characters)") {
			t.Errorf("%s: body %q", e.name, rec.Body.String())
		}
	}
}
