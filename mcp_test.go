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
	"net/url"
	"os"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// These tests talk to /mcp with the official SDK's own CLIENT, through
// newMux, so they measure what a real MCP host sees: the route, the protocol,
// the tool list and the tool results.
//
// OpenAlex is faked by an httptest server that OPENALEX_BASE points at
// (useFakeOpenAlex). It records the query string of every request it gets, so
// a test can read the exact filter, sort, per-page, page and api_key, and
// count the requests. OPENALEX_API_KEY is set to mcpKeySentinel, which must
// never show up in a result, an error or the log.

// TestMain makes sure no test reaches the real OpenAlex or uses a real key:
// OPENALEX_BASE points at a port nothing listens on and OPENALEX_API_KEY is
// cleared. A test that needs either sets it with t.Setenv.
func TestMain(m *testing.M) {
	os.Setenv("OPENALEX_BASE", "http://127.0.0.1:1")
	os.Unsetenv("OPENALEX_API_KEY")
	os.Exit(m.Run())
}

// mcpKeySentinel is the fake OpenAlex key.
const mcpKeySentinel = "MCP_KEY_SENTINEL_67890"

// mcpUpstreamText is in every body the fake sends, so a test can check that
// nothing from the upstream body is passed on or logged.
const mcpUpstreamText = "FAKE_UPSTREAM_BODY_TEXT"

// fakeOpenAlex is the fake upstream. Its reply can change during a test.
type fakeOpenAlex struct {
	mu      sync.Mutex
	queries []url.Values
	status  int
	header  map[string]string
	body    string
	// hold, when set, makes the next request signal entered and wait for
	// release (or the client going away) before it answers.
	hold    bool
	entered chan struct{}
	release chan struct{}
}

func useFakeOpenAlex(t *testing.T, status int, body string) *fakeOpenAlex {
	t.Helper()
	f := &fakeOpenAlex{status: status, body: body}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.queries = append(f.queries, r.URL.Query())
		status, header, body := f.status, f.header, f.body
		hold, entered, release := f.hold, f.entered, f.release
		f.hold = false
		f.mu.Unlock()
		if hold {
			close(entered)
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		for k, v := range header {
			w.Header().Set(k, v)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		io.WriteString(w, body)
	}))
	t.Cleanup(ts.Close)
	t.Setenv("OPENALEX_BASE", ts.URL)
	t.Setenv("OPENALEX_API_KEY", mcpKeySentinel)
	return f
}

func (f *fakeOpenAlex) reply(status int, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.status, f.body = status, body
}

// holdNext makes the next request wait; it returns the entered and release
// channels.
func (f *fakeOpenAlex) holdNext() (entered, release chan struct{}) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hold = true
	f.entered = make(chan struct{})
	f.release = make(chan struct{})
	return f.entered, f.release
}

func (f *fakeOpenAlex) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.queries)
}

func (f *fakeOpenAlex) last(t *testing.T) url.Values {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.queries) == 0 {
		t.Fatal("OpenAlex got no request")
	}
	return f.queries[len(f.queries)-1]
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
	client := mcp.NewClient(&mcp.Implementation{Name: "praxvera-test", Version: "1"}, nil)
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

func callErr(t *testing.T, cs *mcp.ClientSession, args map[string]any) string {
	t.Helper()
	text, isErr := callTool(t, cs, "search_nejm", args)
	if !isErr {
		t.Fatalf("search_nejm %.80v: isError is false, text %.300q", args, text)
	}
	return text
}

func callOK(t *testing.T, cs *mcp.ClientSession, args map[string]any) string {
	t.Helper()
	text, isErr := callTool(t, cs, "search_nejm", args)
	if isErr {
		t.Fatalf("search_nejm %.80v: isError, text %.300q", args, text)
	}
	if !strings.HasPrefix(text, `{"notice":"`) {
		t.Errorf("search_nejm: result does not start with the notice key: %.120q", text)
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

// nejmResult is the search_nejm envelope.
type nejmResult struct {
	Notice    string    `json:"notice"`
	Status    string    `json:"status"`
	Total     int       `json:"total"`
	Page      int       `json:"page"`
	Returned  int       `json:"returned"`
	Requested int       `json:"requested"`
	Truncated bool      `json:"truncated"`
	Results   []nejmRow `json:"results"`
}

type nejmRow struct {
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

func callSearch(t *testing.T, cs *mcp.ClientSession, args map[string]any) (nejmResult, string) {
	t.Helper()
	text := callOK(t, cs, args)
	var res nejmResult
	if err := json.Unmarshal([]byte(text), &res); err != nil {
		t.Fatalf("search_nejm: result is not the JSON envelope: %v (%.300q)", err, text)
	}
	if res.Results == nil {
		t.Errorf("results is null or missing: %.300q", text)
	}
	if res.Returned != len(res.Results) {
		t.Errorf("returned %d, but %d rows", res.Returned, len(res.Results))
	}
	return res, text
}

// The notices, written out here rather than taken from mcp.go so a change to
// either side fails a test. The emoji are the exact UTF-8 bytes.
const (
	info = "\xe2\x84\xb9\xef\xb8\x8f "
	warn = "\xe2\x9a\xa0\xef\xb8\x8f "
	flag = "\xf0\x9f\x9a\xa9 "

	wantNoticeNone    = info + "NO RECORDS - no NEJM work in OpenAlex matched this search. Try fewer or different words or a wider year range. Absence of results is not evidence that no article exists."
	wantNoticeAll     = info + "ALL LISTED - every NEJM work in OpenAlex that matches this search is listed. Abstracts are what OpenAlex holds and can be empty."
	wantNoticeLast    = info + "END OF LIST - this page holds the last matching works; earlier pages hold the rest."
	wantNoticePartial = info + "PARTIAL LIST - total is OpenAlex's real count of matching NEJM works; this call carries only the rows in returned. Tell the user the list is partial and how many match in total. Ask for page + 1 for the next rows."
	wantNoticeCap     = "OpenAlex pages through only the first 10,000 results: narrow the search or the years to reach the rest."
	wantNoticePastEnd = info + "NO ROWS ON THIS PAGE - matching works exist but this page is past the last one. Ask for a lower page."
	wantNoticeCut     = warn + "RESULTS CUT - the list was shortened to fit the size limit. Tell the user the list is incomplete."
)

func wantRetracted(n int) string {
	return flag + "RETRACTED - OpenAlex marks " + fmt.Sprint(n) + " listed work(s) as retracted (is_retracted true). Tell the user which ones before anything else."
}

// ------ fake OpenAlex bodies ------

// oaWork is one OpenAlex work as the fake sends it: five authors, a landing
// page, the NEJM source and the abstract as an inverted index.
func oaWork(i int, abstract string, retracted bool) map[string]any {
	inv := map[string][]int{}
	for pos, w := range strings.Fields(abstract) {
		inv[w] = append(inv[w], pos)
	}
	var authorships []map[string]any
	for a := 1; a <= 5; a++ {
		authorships = append(authorships, map[string]any{"author": map[string]any{"display_name": fmt.Sprintf("Author %d-%d", i, a)}})
	}
	return map[string]any{
		"id":                      fmt.Sprintf("https://openalex.org/W%d", 1000+i),
		"doi":                     fmt.Sprintf("https://doi.org/10.1056/NEJMoa%04d", i),
		"title":                   fmt.Sprintf("Work %02d", i),
		"type":                    "article",
		"publication_year":        2020,
		"publication_date":        "2020-05-01",
		"cited_by_count":          1000 - i,
		"is_retracted":            retracted,
		"abstract_inverted_index": inv,
		"authorships":             authorships,
		"primary_location": map[string]any{
			"landing_page_url": fmt.Sprintf("https://www.nejm.org/doi/full/10.1056/NEJMoa%04d", i),
			"source":           map[string]any{"display_name": "New England Journal of Medicine"},
		},
		"open_access": map[string]any{"is_oa": i%2 == 0},
	}
}

// oaBody is an OpenAlex /works answer with meta.count and the given works.
func oaBody(t *testing.T, count int, works ...map[string]any) string {
	t.Helper()
	if works == nil {
		works = []map[string]any{}
	}
	b, err := json.Marshal(map[string]any{
		"meta":    map[string]any{"count": count, "note": mcpUpstreamText},
		"results": works,
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// oaWorks is n works numbered from 1, each with the given abstract.
func oaWorks(n int, abstract string) []map[string]any {
	var ws []map[string]any
	for i := 1; i <= n; i++ {
		ws = append(ws, oaWork(i, abstract, false))
	}
	return ws
}

// longAbstract is single-spaced words, at least n characters long.
func longAbstract(n int) string {
	var b strings.Builder
	for i := 0; b.Len() < n; i++ {
		if i > 0 {
			b.WriteString(" ")
		}
		fmt.Fprintf(&b, "w%05d", i)
	}
	return b.String()
}

// mcpKeyShape returns the keys of a JSON object, in order, as {"a":,"b":}.
func mcpKeyShape(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		t.Fatalf("not an object: %.200s", raw)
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

// ------ 1, 2: the tool list ------

// 1: exactly one tool, read-only, no required field; the instructions.
func TestMCPListsOneReadOnlyTool(t *testing.T) {
	useFakeOpenAlex(t, 200, oaBody(t, 0))
	cs := connectMCP(t, serveTest(t))
	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("tools/list: %v", err)
	}
	if len(res.Tools) != 1 {
		t.Fatalf("tools/list has %d tools, want 1", len(res.Tools))
	}
	tool := res.Tools[0]
	if tool.Name != "search_nejm" {
		t.Errorf("tool %q, want search_nejm", tool.Name)
	}
	a := tool.Annotations
	if a == nil {
		t.Fatal("no annotations")
	}
	if !a.ReadOnlyHint || !a.IdempotentHint {
		t.Errorf("readOnly=%v idempotent=%v, want both true", a.ReadOnlyHint, a.IdempotentHint)
	}
	if a.DestructiveHint == nil || *a.DestructiveHint {
		t.Error("destructiveHint must be set to false")
	}
	if a.OpenWorldHint == nil || !*a.OpenWorldHint {
		t.Error("openWorldHint must be true")
	}
	if tool.OutputSchema != nil {
		t.Error("has an outputSchema, want none")
	}
	schema, _ := json.Marshal(tool.InputSchema)
	var s struct {
		Required   []string                   `json:"required"`
		Properties map[string]json.RawMessage `json:"properties"`
	}
	json.Unmarshal(schema, &s)
	if len(s.Required) != 0 {
		t.Errorf("required %v, want none", s.Required)
	}
	var props []string
	for k := range s.Properties {
		props = append(props, k)
	}
	sort.Strings(props)
	if want := []string{"from_year", "limit", "page", "query", "sort", "to_year"}; !reflect.DeepEqual(props, want) {
		t.Errorf("properties %v, want %v", props, want)
	}

	instr := cs.InitializeResult().Instructions
	for _, w := range []string{"New England Journal of Medicine", "NEJM) only", "notice field first", "not medical advice", "not evidence", `"server busy, retry shortly"`} {
		if !strings.Contains(instr, w) {
			t.Errorf("instructions lack %q: %q", w, instr)
		}
	}
	if si := cs.InitializeResult().ServerInfo; si == nil || si.Name != "praxvera" || si.Title != "Praxvera" || si.Version != appVersion {
		t.Errorf("server info %+v, want praxvera / Praxvera / %s", si, appVersion)
	}
}

// 2: the description states what the code computes.
func TestMCPToolDescription(t *testing.T) {
	useFakeOpenAlex(t, 200, oaBody(t, 0))
	cs := connectMCP(t, serveTest(t))
	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Tools) != 1 {
		t.Fatalf("tools/list has %d tools, want 1", len(res.Tools))
	}
	d := res.Tools[0].Description
	for _, w := range []string{
		"New England Journal of Medicine (NEJM)", "Only NEJM", "title and abstract", "real count",
		"10,000", "first four, then et al.", "is_retracted", "inclusive", "default 10, max 25",
		"PARTIAL LIST", "RESULTS CUT", "RETRACTED", "Read the abstracts yourself",
	} {
		if !strings.Contains(d, w) {
			t.Errorf("description lacks %q", w)
		}
	}
	const busy = `An error "server busy, retry shortly" means wait a few seconds and call again.`
	if !strings.HasSuffix(d, busy) {
		t.Error("description does not end with the busy rule")
	}
}

// ------ 3, 4: what is sent upstream ------

// 3: the exact filter, sort, per-page, page and api_key each input sends.
func TestMCPUpstreamRequestMapping(t *testing.T) {
	const issn = "primary_location.source.issn:0028-4793"
	cases := []struct {
		name    string
		args    map[string]any
		filter  string
		sort    string
		perPage string
		page    string
	}{
		{"query, from_year, date, limit 7, page 2",
			map[string]any{"query": "heart, failure", "from_year": 2020, "sort": "date", "limit": 7, "page": 2},
			issn + ",publication_year:>2019,title_and_abstract.search:heart failure", "publication_date:desc", "7", "2"},
		{"both years",
			map[string]any{"query": "statin", "from_year": 2019, "to_year": 2021},
			issn + ",publication_year:2019-2021,title_and_abstract.search:statin", "cited_by_count:desc", "10", ""},
		{"to_year only",
			map[string]any{"query": "statin", "to_year": 2021},
			issn + ",publication_year:<2022,title_and_abstract.search:statin", "cited_by_count:desc", "10", ""},
		{"no query",
			map[string]any{"from_year": 2019, "to_year": 2019, "sort": "citations"},
			issn + ",publication_year:2019-2019", "cited_by_count:desc", "10", ""},
		{"defaults",
			map[string]any{},
			issn, "cited_by_count:desc", "10", ""},
	}
	f := useFakeOpenAlex(t, 200, oaBody(t, 0))
	cs := connectMCP(t, serveTest(t))
	for _, c := range cases {
		before := f.count()
		callSearch(t, cs, c.args)
		if n := f.count() - before; n != 1 {
			t.Errorf("%s: %d upstream requests, want 1", c.name, n)
			continue
		}
		q := f.last(t)
		if got := q.Get("filter"); got != c.filter {
			t.Errorf("%s: filter %q, want %q", c.name, got, c.filter)
		}
		if got := q.Get("sort"); got != c.sort {
			t.Errorf("%s: sort %q, want %q", c.name, got, c.sort)
		}
		if got := q.Get("per-page"); got != c.perPage {
			t.Errorf("%s: per-page %q, want %q", c.name, got, c.perPage)
		}
		if _, has := q["page"]; c.page == "" && has {
			t.Errorf("%s: page %q sent, want no page parameter", c.name, q.Get("page"))
		} else if got := q.Get("page"); c.page != "" && got != c.page {
			t.Errorf("%s: page %q, want %q", c.name, got, c.page)
		}
		if got := q.Get("api_key"); got != mcpKeySentinel {
			t.Errorf("%s: api_key %q, want the configured key", c.name, got)
		}
	}
}

// 4: invalid input is a tool error and sends nothing upstream; the paging
// boundary itself is valid.
func TestMCPInvalidInputSendsNothing(t *testing.T) {
	f := useFakeOpenAlex(t, 200, oaBody(t, 0))
	cs := connectMCP(t, serveTest(t))
	maxYear := time.Now().Year() + 1
	cases := []struct {
		args map[string]any
		want string
	}{
		{map[string]any{"limit": 26}, "limit must be between 1 and 25"},
		{map[string]any{"limit": -1}, "limit must be between 1 and 25"},
		{map[string]any{"page": -1}, "page"},
		{map[string]any{"sort": "x"}, "sort"},
		{map[string]any{"query": strings.Repeat("é", 201)}, "200"},
		{map[string]any{"from_year": 1799}, fmt.Sprintf("year out of range (1800 to %d)", maxYear)},
		{map[string]any{"from_year": 2021, "to_year": 2020}, "from_year must not be greater than to_year"},
		{map[string]any{"limit": 25, "page": 401}, "page beyond the OpenAlex 10,000-result paging limit — refine the search"},
	}
	for _, c := range cases {
		text := callErr(t, cs, c.args)
		if !strings.Contains(text, c.want) {
			t.Errorf("%.60v: error %q, want it to contain %q", c.args, text, c.want)
		}
	}
	if n := f.count(); n != 0 {
		t.Errorf("invalid input sent %d upstream requests", n)
	}

	// The boundaries: 25 x 400 is exactly 10,000 results; a 200-rune query.
	callSearch(t, cs, map[string]any{"limit": 25, "page": 400})
	if n := f.count(); n != 1 {
		t.Errorf("limit 25 page 400: %d upstream requests, want 1", n)
	}
	callSearch(t, cs, map[string]any{"query": "  " + strings.Repeat("é", 200) + "  "})
	if n := f.count(); n != 2 {
		t.Errorf("200-rune query: %d upstream requests, want 2", n)
	}
}

// ------ 5 to 11: the result ------

// 5: key order, row shape, the full abstract and the et al. form.
func TestMCPEnvelopeShape(t *testing.T) {
	abstract := longAbstract(2800)
	if n := utf8.RuneCountInString(abstract); n < 2800 {
		t.Fatalf("fixture abstract is %d characters", n)
	}
	useFakeOpenAlex(t, 200, oaBody(t, 1351, oaWork(1, abstract, false), oaWork(2, "", false)))
	cs := connectMCP(t, serveTest(t))
	res, text := callSearch(t, cs, map[string]any{"query": "heart"})
	if got, want := mcpKeyShape(t, json.RawMessage(text)), `{"notice":,"status":,"total":,"page":,"returned":,"requested":,"truncated":,"results":}`; got != want {
		t.Errorf("envelope keys %s, want %s", got, want)
	}
	var raw struct {
		Results []json.RawMessage `json:"results"`
	}
	json.Unmarshal([]byte(text), &raw)
	if len(raw.Results) != 2 {
		t.Fatalf("%d rows, want 2", len(raw.Results))
	}
	const wantRow = `{"title":,"authors":,"article_type":,"year":,"date":,"doi":,"citations":,"is_oa":,"is_retracted":,"url":,"abstract":}`
	for i, r := range raw.Results {
		if got := mcpKeyShape(t, r); got != wantRow {
			t.Errorf("row %d keys %s, want %s", i, got, wantRow)
		}
	}
	if strings.Contains(text, "authors_full") || strings.Contains(text, `"journal"`) {
		t.Errorf("result carries authors_full or journal: %.300q", text)
	}
	r := res.Results[0]
	if r.Abstract != abstract {
		t.Errorf("abstract is %d characters, want the full %d", utf8.RuneCountInString(r.Abstract), utf8.RuneCountInString(abstract))
	}
	want := nejmRow{
		Title: "Work 01", Authors: "Author 1-1, Author 1-2, Author 1-3, Author 1-4 et al.", ArticleType: "article",
		Year: 2020, Date: "2020-05-01", DOI: "10.1056/NEJMoa0001", Citations: 999, IsOA: false, IsRetracted: false,
		URL: "https://www.nejm.org/doi/full/10.1056/NEJMoa0001", Abstract: abstract,
	}
	if r != want {
		t.Errorf("row 0 %+v,\nwant %+v", r, want)
	}
	if res.Results[1].Abstract != "" {
		t.Errorf("row 1 abstract %q, want empty", res.Results[1].Abstract)
	}
	if res.Page != 1 || res.Requested != 10 || res.Truncated {
		t.Errorf("page %d requested %d truncated %v", res.Page, res.Requested, res.Truncated)
	}
}

// 6: total is OpenAlex's meta.count, not the number of rows.
func TestMCPTotalIsMetaCount(t *testing.T) {
	useFakeOpenAlex(t, 200, oaBody(t, 1351, oaWorks(10, "a b c")...))
	cs := connectMCP(t, serveTest(t))
	res, _ := callSearch(t, cs, map[string]any{"query": "heart"})
	if res.Total != 1351 || res.Returned != 10 || res.Status != "ok" || res.Truncated {
		t.Errorf("total %d returned %d status %q truncated %v, want 1351 10 ok false", res.Total, res.Returned, res.Status, res.Truncated)
	}
	if res.Notice != wantNoticePartial {
		t.Errorf("notice %q, want PARTIAL LIST", res.Notice)
	}
}

// 7: ALL LISTED, END OF LIST and NO ROWS ON THIS PAGE.
func TestMCPPageNotices(t *testing.T) {
	f := useFakeOpenAlex(t, 200, oaBody(t, 3, oaWorks(3, "a")...))
	cs := connectMCP(t, serveTest(t))
	res, _ := callSearch(t, cs, map[string]any{"query": "rare"})
	if res.Notice != wantNoticeAll || res.Status != "ok" || res.Total != 3 || res.Returned != 3 {
		t.Errorf("all listed: notice %q status %q total %d returned %d", res.Notice, res.Status, res.Total, res.Returned)
	}

	f.reply(200, oaBody(t, 25, oaWorks(5, "a")...))
	res, _ = callSearch(t, cs, map[string]any{"query": "rare", "page": 3})
	if res.Notice != wantNoticeLast || res.Page != 3 || res.Returned != 5 {
		t.Errorf("end of list: notice %q page %d returned %d", res.Notice, res.Page, res.Returned)
	}

	f.reply(200, oaBody(t, 50))
	res, _ = callSearch(t, cs, map[string]any{"query": "rare", "page": 9})
	if res.Notice != wantNoticePastEnd || res.Status != "ok" || res.Total != 50 || res.Returned != 0 || res.Truncated {
		t.Errorf("past end: notice %q status %q total %d returned %d truncated %v", res.Notice, res.Status, res.Total, res.Returned, res.Truncated)
	}
}

// 8: no match is status none with an empty list.
func TestMCPNone(t *testing.T) {
	useFakeOpenAlex(t, 200, oaBody(t, 0))
	cs := connectMCP(t, serveTest(t))
	res, text := callSearch(t, cs, map[string]any{"query": "zzqx"})
	if res.Status != "none" || res.Notice != wantNoticeNone || res.Total != 0 || res.Returned != 0 || res.Truncated {
		t.Errorf("none: status %q notice %q total %d returned %d truncated %v", res.Status, res.Notice, res.Total, res.Returned, res.Truncated)
	}
	if !strings.Contains(text, `"results":[]`) {
		t.Errorf("results is not []: %.300q", text)
	}
}

// 9: the retracted prefix counts the RETURNED rows only.
func TestMCPRetractedPrefix(t *testing.T) {
	works := oaWorks(5, "a")
	works[1]["is_retracted"] = true
	works[3]["is_retracted"] = true
	f := useFakeOpenAlex(t, 200, oaBody(t, 5, works...))
	cs := connectMCP(t, serveTest(t))
	res, _ := callSearch(t, cs, map[string]any{"query": "x"})
	if want := wantRetracted(2) + " " + wantNoticeAll; res.Notice != want {
		t.Errorf("2 retracted: notice %q,\nwant %q", res.Notice, want)
	}
	if !res.Results[1].IsRetracted || !res.Results[3].IsRetracted || res.Results[0].IsRetracted {
		t.Errorf("is_retracted flags %+v", res.Results)
	}

	f.reply(200, oaBody(t, 5, oaWorks(5, "a")...))
	res, _ = callSearch(t, cs, map[string]any{"query": "x"})
	if res.Notice != wantNoticeAll {
		t.Errorf("0 retracted: notice %q, want ALL LISTED with no prefix", res.Notice)
	}

	// The last row is retracted and is dropped by the byte cut: no prefix.
	works = oaWorks(25, longAbstract(4000))
	works[24]["is_retracted"] = true
	f.reply(200, oaBody(t, 25, works...))
	res, _ = callSearch(t, cs, map[string]any{"query": "x", "limit": 25})
	if !res.Truncated || res.Notice != wantNoticeCut {
		t.Errorf("cut retracted row: truncated %v notice %q, want RESULTS CUT with no prefix", res.Truncated, res.Notice)
	}

	// The first row is retracted and kept: the prefix goes before the cut notice.
	works = oaWorks(25, longAbstract(4000))
	works[0]["is_retracted"] = true
	f.reply(200, oaBody(t, 25, works...))
	res, _ = callSearch(t, cs, map[string]any{"query": "x", "limit": 25})
	if want := wantRetracted(1) + " " + wantNoticeCut; res.Notice != want {
		t.Errorf("kept retracted row: notice %q,\nwant %q", res.Notice, want)
	}
}

// 10: the 10,000-result sentence is added only above 10,000.
func TestMCPCapSentence(t *testing.T) {
	f := useFakeOpenAlex(t, 200, oaBody(t, 12000, oaWorks(10, "a")...))
	cs := connectMCP(t, serveTest(t))
	res, _ := callSearch(t, cs, map[string]any{})
	if want := wantNoticePartial + " " + wantNoticeCap; res.Notice != want {
		t.Errorf("total 12000: notice %q,\nwant %q", res.Notice, want)
	}
	f.reply(200, oaBody(t, 9000, oaWorks(10, "a")...))
	res, _ = callSearch(t, cs, map[string]any{})
	if res.Notice != wantNoticePartial {
		t.Errorf("total 9000: notice %q, want PARTIAL LIST alone", res.Notice)
	}
}

// 11: a result over 80,000 bytes loses rows from the end.
func TestMCPCutToTheByteBudget(t *testing.T) {
	if mcpResultBudget != 80000 {
		t.Fatalf("mcpResultBudget = %d, want 80000", mcpResultBudget)
	}
	useFakeOpenAlex(t, 200, oaBody(t, 25, oaWorks(25, longAbstract(4000))...))
	cs := connectMCP(t, serveTest(t))
	res, text := callSearch(t, cs, map[string]any{"query": "x", "limit": 25})
	if len(text) > 80000 {
		t.Errorf("result is %d bytes, want <= 80000", len(text))
	}
	if !res.Truncated || res.Notice != wantNoticeCut || res.Status != "ok" {
		t.Errorf("cut envelope notice=%q status=%q truncated=%v", res.Notice, res.Status, res.Truncated)
	}
	if res.Returned == 0 || res.Returned >= 25 || res.Requested != 25 || res.Total != 25 {
		t.Errorf("returned %d, requested %d, total %d", res.Returned, res.Requested, res.Total)
	}
	for i, r := range res.Results {
		if want := fmt.Sprintf("Work %02d", i+1); r.Title != want {
			t.Errorf("row %d is %q, want %q: rows must be dropped from the end", i, r.Title, want)
		}
	}
}

// ------ 12, 13: failures and the slot ------

// 12: every upstream failure is one fixed message, with nothing from the key,
// the upstream body or the query in the result, the error or the log.
func TestMCPUpstreamFailures(t *testing.T) {
	const query = "zebrafishquery"
	cases := []struct {
		status int
		body   string
		want   string
		label  string
	}{
		{429, mcpUpstreamText + " slow down", "server busy, retry shortly", "busy"},
		{401, mcpUpstreamText + " unauthorized", "upstream data source failed, try again later", "upstream"},
		{403, mcpUpstreamText + " forbidden", "upstream data source failed, try again later", "upstream"},
		{409, mcpUpstreamText + " quota", "upstream data source failed, try again later", "upstream"},
		{500, mcpUpstreamText + " boom", "upstream data source failed, try again later", "upstream"},
		{400, mcpUpstreamText + " bad request", "upstream data source failed, try again later", "upstream"},
		{200, mcpUpstreamText + " not json", "upstream data source failed, try again later", "upstream"},
	}
	f := useFakeOpenAlex(t, 200, "")
	cs := connectMCP(t, serveTest(t))
	for _, c := range cases {
		logs := captureMCPLog(t)
		f.mu.Lock()
		f.status, f.body = c.status, c.body+" "+mcpKeySentinel+" api_key="+mcpKeySentinel
		f.header = map[string]string{"Retry-After": "7"}
		f.mu.Unlock()
		text := callErr(t, cs, map[string]any{"query": query})
		if text != c.want {
			t.Errorf("HTTP %d: error %q, want %q", c.status, text, c.want)
		}
		if !strings.Contains(logs.String(), "status=error err="+c.label+" ") {
			t.Errorf("HTTP %d: log lacks err=%s: %q", c.status, c.label, logs.String())
		}
		for where, s := range map[string]string{"error": text, "log": logs.String()} {
			for _, bad := range []string{mcpKeySentinel, "api_key=", mcpUpstreamText, query} {
				if strings.Contains(s, bad) {
					t.Errorf("HTTP %d: %s contains %q: %q", c.status, where, bad, s)
				}
			}
		}
	}
}

// 12: an upstream that never answers, with a short deadline, is stopped (or
// timed out), and the slot comes back.
func TestMCPUpstreamNeverAnswers(t *testing.T) {
	f := useFakeOpenAlex(t, 200, oaBody(t, 0))
	entered, release := f.holdNext()
	defer close(release)
	logs := captureMCPLog(t)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	res, _, err := mcpSearchNEJM(ctx, nil, mcpSearchNEJMInput{Query: "zebrafishquery"})
	select {
	case <-entered:
	default:
		t.Error("the call never reached OpenAlex")
	}
	if res != nil || (!errors.Is(err, errMCPStopped) && !errors.Is(err, errMCPTimeout)) {
		t.Errorf("result %v error %v, want %q or %q", res, err, errMCPStopped, errMCPTimeout)
	}
	if err != nil && err.Error() != "request stopped, try again" && err.Error() != "data source did not respond in time, try again shortly" {
		t.Errorf("error text %q", err)
	}
	if !regexp.MustCompile(`mcp: tool=search_nejm limit=10 page=1 status=error err=(stopped|timeout) ms=\d+`).MatchString(logs.String()) {
		t.Errorf("log lacks the error line: %q", logs.String())
	}
	for _, bad := range []string{mcpKeySentinel, "api_key=", "zebrafishquery"} {
		if strings.Contains(logs.String(), bad) {
			t.Errorf("log contains %q: %q", bad, logs.String())
		}
	}
	if n := len(mcpSem); n != 0 {
		t.Errorf("MCP slot still held after the stop: %d", n)
	}
}

// 13: one slot. A second call while the first is held is busy and sends
// nothing; the slot is released after an error.
func TestMCPSemaphoreOneRequest(t *testing.T) {
	if mcpSlots != 1 {
		t.Fatalf("mcpSlots = %d, want 1", mcpSlots)
	}
	if mcpSlotWait != 3*time.Second {
		t.Fatalf("mcpSlotWait = %v, want 3s", mcpSlotWait)
	}
	oldWait := mcpSlotWait
	mcpSlotWait = 100 * time.Millisecond
	t.Cleanup(func() { mcpSlotWait = oldWait })

	f := useFakeOpenAlex(t, 200, oaBody(t, 3, oaWorks(3, "a")...))
	cs := connectMCP(t, serveTest(t))
	logs := captureMCPLog(t)
	entered, release := f.holdNext()
	type result struct {
		text  string
		isErr bool
		err   error
	}
	first := make(chan result, 1)
	go func() {
		text, isErr, _, err := callToolErr(cs, "search_nejm", map[string]any{"query": "held"})
		first <- result{text, isErr, err}
	}()
	select {
	case <-entered:
	case <-time.After(20 * time.Second):
		close(release)
		t.Fatal("the first MCP call never reached OpenAlex")
	}
	if text := callErr(t, cs, map[string]any{"query": "second"}); text != "server busy, retry shortly" {
		t.Errorf("second MCP call: error %q, want \"server busy, retry shortly\"", text)
	}
	if n := f.count(); n != 1 {
		t.Errorf("upstream requests with the MCP slot held: %d, want 1", n)
	}
	if !strings.Contains(logs.String(), "status=error err=busy ") {
		t.Errorf("log lacks err=busy: %q", logs.String())
	}
	close(release)
	if r := <-first; r.err != nil || r.isErr {
		t.Fatalf("first MCP call: err=%v isError=%v text=%q", r.err, r.isErr, r.text)
	}

	// An upstream error must give the slot back.
	f.reply(500, mcpUpstreamText)
	if text := callErr(t, cs, map[string]any{"query": "x"}); text != "upstream data source failed, try again later" {
		t.Errorf("500: error %q", text)
	}
	if n := len(mcpSem); n != 0 {
		t.Errorf("MCP slot still held after an error: %d", n)
	}
	f.reply(200, oaBody(t, 3, oaWorks(3, "a")...))
	callSearch(t, cs, map[string]any{"query": "x"})
}

// ------ 14 to 17: transport, bytes, web routes, log lines ------

// 14: a POST a browser marks as cross-site is refused before any tool runs.
func TestMCPCrossOriginPostIsRefused(t *testing.T) {
	f := useFakeOpenAlex(t, 200, oaBody(t, 0))
	ts := serveTest(t)
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"search_nejm","arguments":{"query":"asthma"}}}`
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
	if n := f.count(); n != 0 {
		t.Errorf("cross-origin POST sent %d upstream requests", n)
	}
}

// 15: the emoji are UTF-8 bytes in the raw text, never \u escapes, and "&"
// stays "&".
func TestMCPNoticeBytes(t *testing.T) {
	works := oaWorks(3, "a & b")
	works[0]["title"] = "Heart & Lung <Study>"
	works[1]["is_retracted"] = true
	f := useFakeOpenAlex(t, 200, oaBody(t, 3, works...))
	cs := connectMCP(t, serveTest(t))
	texts := []string{callOK(t, cs, map[string]any{"query": "heart & lung"})}
	if got := f.last(t).Get("filter"); !strings.HasSuffix(got, "title_and_abstract.search:heart & lung") {
		t.Errorf("upstream filter %q, want the query with &", got)
	}
	f.reply(200, oaBody(t, 25, oaWorks(25, longAbstract(4000))...))
	texts = append(texts, callOK(t, cs, map[string]any{"limit": 25}))
	all := strings.Join(texts, "\n")
	for name, b := range map[string][]byte{
		"info": {0xe2, 0x84, 0xb9, 0xef, 0xb8, 0x8f},
		"warn": {0xe2, 0x9a, 0xa0, 0xef, 0xb8, 0x8f},
		"flag": {0xf0, 0x9f, 0x9a, 0xa9},
	} {
		if !bytes.Contains([]byte(all), b) {
			t.Errorf("raw text lacks the %s bytes % x", name, b)
		}
	}
	for _, bad := range []string{"\\u2139", "\\u26a0", "\\ud83d", "\\u0026", "\\u003c"} {
		if strings.Contains(all, bad) {
			t.Errorf("raw text contains %s", bad)
		}
	}
	if !strings.Contains(texts[0], `"title":"Heart & Lung <Study>"`) {
		t.Errorf("title not kept as is: %.300q", texts[0])
	}
}

// 16: /mcp leaves the web routes as they were.
func TestWebRoutesUnchangedByMCP(t *testing.T) {
	f := useFakeOpenAlex(t, 200, oaBody(t, 1351, oaWorks(2, "a b")...))
	ts := serveTest(t)

	resp, err := http.Post(ts.URL+"/api/search", "application/json", strings.NewReader(`{"query":"heart"}`))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	var out struct {
		Total    int              `json:"total"`
		Page     int              `json:"page"`
		Articles []map[string]any `json:"articles"`
		Query    string           `json:"openalex_query"`
	}
	if resp.StatusCode != http.StatusOK || json.Unmarshal(body, &out) != nil {
		t.Fatalf("POST /api/search: %d %.300s", resp.StatusCode, body)
	}
	if out.Total != 1351 || out.Page != 1 || len(out.Articles) != 2 || out.Query == "" || strings.Contains(out.Query, "api_key") {
		t.Errorf("POST /api/search: %+v", out)
	}
	if a := out.Articles[0]; a["authors_full"] != "Author 1-1 and Author 1-2 and Author 1-3 and Author 1-4 and Author 1-5" || a["journal"] != "New England Journal of Medicine" {
		t.Errorf("web row lost authors_full or journal: %v", a)
	}
	if got := f.last(t).Get("per-page"); got != "20" {
		t.Errorf("web per-page %q, want 20", got)
	}
	resp, err = http.Post(ts.URL+"/api/search", "application/json", strings.NewReader(`{"query":"x","from_year":2021,"to_year":2020}`))
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest || string(body) != "from_year must not be greater than to_year\n" {
		t.Errorf("POST /api/search bad years: %d %q", resp.StatusCode, body)
	}

	for _, p := range []string{"/", "/healthz", "/version"} {
		resp, err := http.Get(ts.URL + p)
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("GET %s: status %d, want 200", p, resp.StatusCode)
		}
	}

	// /mcp is registered: an initialize POST is answered by the MCP handler.
	initBody := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", strings.NewReader(initBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `"praxvera"`) {
		t.Errorf("POST /mcp initialize: %d %.300s", resp.StatusCode, body)
	}
}

// 17: the ok and error log lines, with no query text.
func TestMCPLogLines(t *testing.T) {
	f := useFakeOpenAlex(t, 200, oaBody(t, 1351, oaWorks(7, "a")...))
	cs := connectMCP(t, serveTest(t))
	logs := captureMCPLog(t)
	_, text := callSearch(t, cs, map[string]any{"query": "zebrafishquery", "from_year": 2019, "limit": 7, "page": 2})
	okLine := regexp.MustCompile(`(?m)mcp: tool=search_nejm limit=7 page=2 status=ok bytes=(\d+) ms=\d+$`)
	m := okLine.FindStringSubmatch(logs.String())
	if m == nil {
		t.Fatalf("no ok line: %q", logs.String())
	}
	if m[1] != fmt.Sprint(len(text)) {
		t.Errorf("bytes=%s, want %d", m[1], len(text))
	}

	f.reply(200, oaBody(t, 0))
	callSearch(t, cs, map[string]any{"query": "zebrafishquery"})
	if !regexp.MustCompile(`(?m)mcp: tool=search_nejm limit=10 page=1 status=none bytes=\d+ ms=\d+$`).MatchString(logs.String()) {
		t.Errorf("no none line: %q", logs.String())
	}

	f.reply(503, mcpUpstreamText)
	callErr(t, cs, map[string]any{"query": "zebrafishquery", "limit": 3})
	if !regexp.MustCompile(`(?m)mcp: tool=search_nejm limit=3 page=1 status=error err=upstream ms=\d+$`).MatchString(logs.String()) {
		t.Errorf("no error line: %q", logs.String())
	}
	for _, bad := range []string{"zebrafishquery", "year", mcpKeySentinel, "api_key="} {
		if strings.Contains(logs.String(), bad) {
			t.Errorf("log contains %q: %q", bad, logs.String())
		}
	}
}
