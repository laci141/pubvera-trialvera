package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestCheckTextLengths(t *testing.T) {
	ok500 := strings.Repeat("a", 500)
	over := strings.Repeat("a", 501)
	// 500 two-byte characters are 1000 bytes: the limit counts characters.
	accents500 := strings.Repeat("á", 500)
	accents501 := strings.Repeat("á", 501)

	cases := []struct {
		name string
		req  request
		want string // "" = no error, else the field named in the error
	}{
		{"empty", request{}, ""},
		{"query at limit", request{Query: ok500}, ""},
		{"query over", request{Query: over}, "query"},
		{"accents at limit", request{Query: accents500}, ""},
		{"accents over", request{Query: accents501}, "query"},
		{"spaces around do not count", request{Query: "  " + ok500 + "  "}, ""},
		{"nctid over", request{Nctid: over}, "nctid"},
		{"condition over", request{Condition: over}, "condition"},
		{"drug1 over", request{Drug1: over}, "drug1"},
		{"drug2 over", request{Drug2: over}, "drug2"},
		{"area over", request{Area: over}, "area"},
		{"term over", request{Term: over}, "term"},
		{"drug over", request{Drug: over}, "drug"},
		{"resource over", request{Resource: over}, "resource"},
		{"id over", request{ID: over}, "id"},
		{"file over", request{File: over}, "file"},
		{"interface over", request{Interface: over}, "interface"},
		{"text over", request{Text: over}, "text"},
	}
	for _, c := range cases {
		err := checkTextLengths(c.req)
		if c.want == "" {
			if err != nil {
				t.Errorf("%s: unexpected error %v", c.name, err)
			}
			continue
		}
		if err == nil {
			t.Errorf("%s: expected an error", c.name)
			continue
		}
		want := c.want + " is too long (max 500 characters)"
		if err.Error() != want {
			t.Errorf("%s: got %q, want %q", c.name, err.Error(), want)
		}
	}
}

// The check must sit in front of the command lookup: an over-long field gets
// the length message, with the status 400, before anything is run.
func TestHandleGroupRejectsLongText(t *testing.T) {
	body := `{"command":"search","query":"` + strings.Repeat("a", 501) + `"}`
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/search-discovery", strings.NewReader(body))
	handleGroup(rec, req, "search-discovery")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status %d, want 400; body %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "query is too long (max 500 characters)") {
		t.Fatalf("body %q lacks the length message", rec.Body.String())
	}
}
