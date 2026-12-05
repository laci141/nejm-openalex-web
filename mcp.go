package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The /mcp endpoint lets Claude (claude.ai, the desktop app, the mobile apps)
// search NEJM through OpenAlex as one MCP tool. Same transport and helpers as
// pubvera-trialvera's mcp.go.
//
// Tool (read-only: it only reads OpenAlex and changes nothing anywhere):
//
//   - search_nejm {query, from_year, to_year, sort, limit, page}: one OpenAlex
//     /works request through runSearch (main.go), the same filter, sort and
//     paging the web search sends. Rows are flattened to 11 keys (no
//     authors_full, no journal; the abstract is full, never clipped) in
//     {notice, status, total, page, returned, requested, truncated, results}.
//     total is OpenAlex's meta.count. limit: default 10, max 25.
//
// Cost (measured 2026-12-04 on the live server): 25 rows 71504 bytes in
// 1.4 s, 100 rows 272420 bytes in 2.0 s; abstracts are 73 percent of the
// bytes. That is why limit stops at 25 and every result has a byte budget.
//
// Why one slot and no token bucket: with mcpSlots = 1, /mcp has at most one
// OpenAlex request in flight at a time. The OpenAlex rate limit with the
// shared key was NOT measured, so there is no token bucket tuned to a number
// nobody measured.
//
// Byte budget: a result is at most mcpResultBudget bytes, notice included.
// Rows are dropped from the end until it fits, and the notice (⚠️ RESULTS
// CUT) and truncated say so.
//
// Transport choices, all set in newMCPHandler:
//
//   - Stateless: no Mcp-Session-Id, no per-client state kept in memory.
//   - JSONResponse: answers are application/json, not an event stream.
//   - MaxRequestBodyBytes: 64 KiB; a call is a few hundred bytes.
//
// Access control is NOT in this file (Caddy, see pubvera-infra). What this
// file adds, in the order a call meets them: input validation, one OpenAlex
// request at a time (mcpSem), a byte budget per result, and cross-origin
// protection against browser requests. Nothing from OpenAlex's error bodies
// and nothing of the API key is ever returned or logged; the log lines carry
// no query and no years.

// mcpSlots is how many search_nejm calls may reach OpenAlex at once. One:
// see above.
const mcpSlots = 1

// mcpSem is the MCP slot. A call that finds it taken waits up to mcpSlotWait
// (a judgement; a var so tests can shorten it) and then fails as busy.
var (
	mcpSem      = make(chan struct{}, mcpSlots)
	mcpSlotWait = 3 * time.Second
)

// Row limits. 0 or absent means the default.
const (
	mcpDefaultLimit = 10
	mcpMaxLimit     = 25
)

// mcpResultBudget caps the bytes of one tool result: the whole marshalled
// envelope, notice included.
const mcpResultBudget = 80000

// mcpMaxRunes is the longest query the tool accepts, after trimming.
const mcpMaxRunes = 200

// The notice prefixes: the info, warning and flag emoji, each followed by a
// space.
const (
	mcpInfo = "ℹ️ "
	mcpWarn = "⚠️ "
	mcpFlag = "🚩 "
)

// The fixed notices. Every successful result starts with one of them, after
// the retracted prefix when a returned row is retracted.
const (
	mcpNoticeNone    = mcpInfo + "NO RECORDS - no NEJM work in OpenAlex matched this search. Try fewer or different words or a wider year range. Absence of results is not evidence that no article exists."
	mcpNoticeAll     = mcpInfo + "ALL LISTED - every NEJM work in OpenAlex that matches this search is listed. Abstracts are what OpenAlex holds and can be empty."
	mcpNoticeLast    = mcpInfo + "END OF LIST - this page holds the last matching works; earlier pages hold the rest."
	mcpNoticePartial = mcpInfo + "PARTIAL LIST - total is OpenAlex's real count of matching NEJM works; this call carries only the rows in returned. Tell the user the list is partial and how many match in total. Ask for page + 1 for the next rows."
	// mcpNoticeCap follows mcpNoticePartial, after one space, when total is
	// above maxBasicResults.
	mcpNoticeCap     = "OpenAlex pages through only the first 10,000 results: narrow the search or the years to reach the rest."
	mcpNoticePastEnd = mcpInfo + "NO ROWS ON THIS PAGE - matching works exist but this page is past the last one. Ask for a lower page."
	mcpNoticeCut     = mcpWarn + "RESULTS CUT - the list was shortened to fit the size limit. Tell the user the list is incomplete."
)

// mcpRetractedPrefix goes before the notice, with one space, when n >= 1 of
// the returned rows has is_retracted true.
func mcpRetractedPrefix(n int) string {
	return mcpFlag + "RETRACTED - OpenAlex marks " + strconv.Itoa(n) + " listed work(s) as retracted (is_retracted true). Tell the user which ones before anything else."
}

// mcpInstructions is sent to the client at initialize.
const mcpInstructions = "Praxvera searches the New England Journal of Medicine (NEJM) only, through OpenAlex: titles, authors, years, citation counts and abstracts. " +
	"Every tool result starts with a notice field: read the notice field first and follow it. " +
	"Results are bibliographic records, not medical advice. " +
	"Read an abstract before saying what a study found. " +
	"Absence of records is not evidence that no article exists. " +
	"An error \"server busy, retry shortly\" means wait a few seconds before calling again."

// mcpNEJMDescription states what search_nejm computes.
const mcpNEJMDescription = "Search the New England Journal of Medicine (NEJM) through OpenAlex. " +
	"Only NEJM: no other journal is searched. " +
	"The query is matched against title and abstract; an empty query lists NEJM works by the year range alone. " +
	"total is OpenAlex's real count of matching works, not the number of rows; returned is how many rows this call carries. " +
	"Rows are one page, sorted by citations (default) or by date (newest first); ask for page 2, 3 and so on for more rows; OpenAlex pages through only the first 10,000 results. " +
	"Each row has title, authors (first four, then et al.), article_type (article, review, erratum, editorial, letter and others), year, date, doi, citations, is_oa, is_retracted (OpenAlex's own flag), url and abstract (the full abstract as OpenAlex holds it; it can be empty). " +
	"from_year and to_year are inclusive and either may be left out. " +
	"limit: default 10, max 25 a call. " +
	"Read the abstracts yourself before stating what a study found. " +
	"Read the \"notice\" field first: if it says PARTIAL LIST or RESULTS CUT, the user must be told the list is partial; if it says RETRACTED, the user must be told. " +
	"An error \"server busy, retry shortly\" means wait a few seconds and call again."

// mcpSearchNEJMInput is the tool input. The jsonschema tags become the field
// descriptions Claude reads; every field has omitempty, so none is required.
type mcpSearchNEJMInput struct {
	Query    string `json:"query,omitempty" jsonschema:"words to match in title and abstract; empty = every NEJM work in the year range; max 200 characters; commas count as spaces"`
	FromYear int    `json:"from_year,omitempty" jsonschema:"first year, inclusive"`
	ToYear   int    `json:"to_year,omitempty" jsonschema:"last year, inclusive"`
	Sort     string `json:"sort,omitempty" jsonschema:"\"citations\" (most cited first, default) or \"date\" (newest first)"`
	Limit    int    `json:"limit,omitempty" jsonschema:"rows per call, 1 to 25, default 10"`
	Page     int    `json:"page,omitempty" jsonschema:"1 or more, default 1"`
}

// readOnlyTool marks a tool as reading only. OpenWorldHint is true: the tool
// reaches OpenAlex. DestructiveHint is set to false explicitly, because MCP
// reads a missing destructiveHint as true.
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

// newMCPServer builds the MCP server with its one tool. One server serves
// every request: the handler is stateless and the tool keeps no state.
func newMCPServer() *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{
		Name:    "praxvera",
		Title:   "Praxvera",
		Version: appVersion,
	}, &mcp.ServerOptions{Instructions: mcpInstructions})

	mcp.AddTool(s, readOnlyTool("search_nejm", "Search NEJM through OpenAlex", mcpNEJMDescription), mcpSearchNEJM)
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

// Tool error messages: fixed and short. Nothing OpenAlex sends and nothing of
// the API key is ever passed on.
var (
	errMCPBusy       = errors.New("server busy, retry shortly")
	errMCPStopped    = errors.New("request stopped, try again")
	errMCPTimeout    = errors.New("data source did not respond in time, try again shortly")
	errMCPUpstream   = errors.New("upstream data source failed, try again later")
	errMCPUnexpected = errors.New("unexpected data")
	errMCPTooLarge   = errors.New("result too large")
)

// mcpErrLabel is the log-safe name of a tool error.
func mcpErrLabel(err error) string {
	switch {
	case errors.Is(err, errMCPBusy):
		return "busy"
	case errors.Is(err, errMCPStopped):
		return "stopped"
	case errors.Is(err, errMCPTimeout):
		return "timeout"
	case errors.Is(err, errMCPUpstream):
		return "upstream"
	case errors.Is(err, errMCPTooLarge):
		return "too_large"
	default:
		return "unexpected"
	}
}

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

// ------ search_nejm ------

// mcpNEJMEnvelope is what search_nejm returns, in this key order, so "notice"
// is the first thing the model reads. Total is OpenAlex's meta.count, not the
// number of rows.
type mcpNEJMEnvelope struct {
	Notice    string       `json:"notice"`
	Status    string       `json:"status"`
	Total     int          `json:"total"`
	Page      int          `json:"page"`
	Returned  int          `json:"returned"`
	Requested int          `json:"requested"`
	Truncated bool         `json:"truncated"`
	Results   []mcpNEJMRow `json:"results"`
}

// mcpNEJMRow is one work, in this key order. The web row's authors_full and
// journal are left out: every row is NEJM, and authors already lists four.
type mcpNEJMRow struct {
	Title       string `json:"title"`
	Authors     string `json:"authors"`
	ArticleType string `json:"article_type"`
	Year        int    `json:"year"`
	Date        string `json:"date"`
	DOI         string `json:"doi"`
	Citations   int    `json:"citations"`
	IsOA        bool   `json:"is_oa"`
	IsRetracted bool   `json:"is_retracted"`
	URL         string `json:"url"`
	Abstract    string `json:"abstract"`
}

func mcpSearchNEJM(ctx context.Context, _ *mcp.CallToolRequest, in mcpSearchNEJMInput) (*mcp.CallToolResult, any, error) {
	req, err := mcpSearchArgs(in)
	if err != nil {
		return nil, nil, err
	}
	limit, page := req.PerPage, req.Page
	start := time.Now()
	text, status, err := mcpSearchRun(ctx, req)
	ms := time.Since(start).Milliseconds()
	if err != nil {
		log.Printf("mcp: tool=search_nejm limit=%d page=%d status=error err=%s ms=%d", limit, page, mcpErrLabel(err), ms)
		return nil, nil, err
	}
	log.Printf("mcp: tool=search_nejm limit=%d page=%d status=%s bytes=%d ms=%d", limit, page, status, len(text), ms)
	return mcpText(text), nil, nil
}

// mcpSearchArgs checks the input and maps it to a searchRequest. Years and
// paging are checked by validateSearchRequest, the web search's own check;
// its messages carry no secret, so they are passed through.
func mcpSearchArgs(in mcpSearchNEJMInput) (searchRequest, error) {
	q := strings.TrimSpace(in.Query)
	if utf8.RuneCountInString(q) > mcpMaxRunes {
		return searchRequest{}, fmt.Errorf("query must be at most %d characters", mcpMaxRunes)
	}
	limit := in.Limit
	if limit == 0 {
		limit = mcpDefaultLimit
	} else if limit < 0 || limit > mcpMaxLimit {
		return searchRequest{}, fmt.Errorf("limit must be between 1 and %d", mcpMaxLimit)
	}
	page := in.Page
	if page == 0 {
		page = 1
	} else if page < 0 {
		return searchRequest{}, errors.New("page must be 1 or more")
	}
	var sortBy string
	switch in.Sort {
	case "", "citations":
	case "date":
		sortBy = "date"
	default:
		return searchRequest{}, errors.New(`sort must be "citations" or "date"`)
	}
	req := searchRequest{Query: q, FromYear: in.FromYear, ToYear: in.ToYear, PerPage: limit, Page: page, Sort: sortBy}
	if _, msg := validateSearchRequest(&req); msg != "" {
		return searchRequest{}, errors.New(msg)
	}
	return req, nil
}

// mcpSearchRun takes the MCP slot, runs the search and returns the result
// text and its status. The error is always one of the errMCP* values.
func mcpSearchRun(ctx context.Context, req searchRequest) (text, status string, err error) {
	if err := mcpAcquire(ctx); err != nil {
		log.Printf("mcp: busy tool=search_nejm")
		return "", "", err
	}
	defer mcpRelease()
	resp, fail := runSearch(ctx, req)
	if fail != nil {
		switch {
		case ctx.Err() != nil:
			return "", "", errMCPStopped
		case fail.Code == http.StatusServiceUnavailable:
			return "", "", errMCPBusy
		case fail.Code == http.StatusGatewayTimeout:
			return "", "", errMCPTimeout
		default:
			return "", "", errMCPUpstream
		}
	}
	return mcpSearchFit(resp, req.PerPage, req.Page)
}

// mcpSearchFit builds the envelope and drops rows from the end until the
// marshalled text fits mcpResultBudget.
func mcpSearchFit(resp searchResponse, limit, page int) (text, status string, err error) {
	rows := make([]mcpNEJMRow, 0, len(resp.Articles))
	for _, a := range resp.Articles {
		rows = append(rows, mcpNEJMRow{
			Title:       a.Title,
			Authors:     a.Authors,
			ArticleType: a.ArticleType,
			Year:        a.Year,
			Date:        a.Date,
			DOI:         a.DOI,
			Citations:   a.Citations,
			IsOA:        a.IsOA,
			IsRetracted: a.IsRetracted,
			URL:         a.URL,
			Abstract:    a.Abstract,
		})
	}
	env := mcpNEJMEnvelope{Total: resp.Total, Page: page, Requested: limit}
	offset := (page - 1) * limit
	for k := len(rows); k >= 0; k-- {
		env.Results = rows[:k]
		env.Returned = k
		env.Truncated = k < len(rows)
		env.Status, env.Notice = mcpNEJMNotice(env, offset)
		b, err := mcpMarshal(env)
		if err != nil {
			return "", "", errMCPUnexpected
		}
		if len(b) <= mcpResultBudget {
			return string(b), env.Status, nil
		}
	}
	return "", "", errMCPTooLarge
}

// mcpNEJMNotice returns the status and the notice for an envelope whose
// counts and rows are set. A cut wins over every other notice; the retracted
// prefix counts only the rows that are returned.
func mcpNEJMNotice(env mcpNEJMEnvelope, offset int) (status, notice string) {
	status = "ok"
	if env.Total == 0 {
		status = "none"
	}
	switch {
	case env.Truncated:
		notice = mcpNoticeCut
	case env.Total == 0:
		notice = mcpNoticeNone
	case env.Returned == 0:
		notice = mcpNoticePastEnd
	case offset+env.Returned < env.Total:
		notice = mcpNoticePartial
		if env.Total > maxBasicResults {
			notice += " " + mcpNoticeCap
		}
	case env.Page == 1:
		notice = mcpNoticeAll
	default:
		notice = mcpNoticeLast
	}
	n := 0
	for _, r := range env.Results {
		if r.IsRetracted {
			n++
		}
	}
	if n > 0 {
		notice = mcpRetractedPrefix(n) + " " + notice
	}
	return status, notice
}
