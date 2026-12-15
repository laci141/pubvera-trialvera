package main

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

// maxTextRunes is the longest any free-text request field may be, counted in
// characters (runes) after trimming. The page shows the same number in its
// "N / 500" counters (index.html TEXT_MAX) and sets maxlength="500" on the
// boxes, so a browser user is stopped before the server ever has to say no.
//
// Without a cap a field went to the CLI as one argument (the Linux limit for a
// single argument is 131072 bytes, past which the exec fails) and, with a key,
// into the LLM prompt as well. The MCP tools keep their own, stricter limit
// (mcpMaxRunes).
const maxTextRunes = 500

// checkTextLengths returns an error naming the first request field whose
// trimmed value is longer than maxTextRunes characters, or nil. The order is
// fixed so the message is stable. The Provider, Model, Command and Format
// fields have their own validation and are not listed.
func checkTextLengths(req request) error {
	fields := []struct{ name, value string }{
		{"query", req.Query},
		{"nctid", req.Nctid},
		{"condition", req.Condition},
		{"drug1", req.Drug1},
		{"drug2", req.Drug2},
		{"area", req.Area},
		{"term", req.Term},
		{"drug", req.Drug},
		{"resource", req.Resource},
		{"id", req.ID},
		{"file", req.File},
		{"interface", req.Interface},
		{"text", req.Text},
	}
	for _, f := range fields {
		if utf8.RuneCountInString(strings.TrimSpace(f.value)) > maxTextRunes {
			return fmt.Errorf("%s is too long (max %d characters)", f.name, maxTextRunes)
		}
	}
	return nil
}
