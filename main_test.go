package main

import (
	"compress/gzip"
	"crypto/tls"
	"encoding/xml"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestParseMeta(t *testing.T) {
	tests := []struct {
		name      string
		raw       string
		wantTitle string
		wantTags  []string
		wantBody  string
	}{
		{
			name:      "standard headers with separator",
			raw:       "title: Hello World\ntag: Go, Web, blog\n--\n\nBody line 1\nBody line 2",
			wantTitle: "Hello World",
			wantTags:  []string{"go", "web", "blog"},
			wantBody:  "Body line 1\nBody line 2",
		},
		{
			name:      "missing title and empty tags",
			raw:       "tag:  \n\nOnly body",
			wantTitle: "",
			wantTags:  nil,
			wantBody:  "Only body",
		},
		{
			name:      "triple dash separator",
			raw:       "title: Test Post\ntag: sql, postgre\n---\n\nSELECT 1;",
			wantTitle: "Test Post",
			wantTags:  []string{"sql", "postgre"},
			wantBody:  "SELECT 1;",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			title, tags, body := parseMeta(tc.raw)
			if title != tc.wantTitle {
				t.Fatalf("title = %q, want %q", title, tc.wantTitle)
			}
			if !reflect.DeepEqual(tags, tc.wantTags) {
				t.Fatalf("tags = %v, want %v", tags, tc.wantTags)
			}
			if body != tc.wantBody {
				t.Fatalf("body = %q, want %q", body, tc.wantBody)
			}
		})
	}
}

func TestExtractSummary(t *testing.T) {
	longUTF8 := strings.Repeat("Don’t ", 45)
	tests := []struct {
		name       string
		body       string
		maxRunes   int
		wantPrefix string
		wantEllip  bool
	}{
		{
			name:       "skips headings and code fences",
			body:       "# Heading\n\n```go\nfmt.Println(\"skip\")\n```\n\nHello **world** and `code`.",
			maxRunes:   200,
			wantPrefix: "Hello world and code.",
			wantEllip:  false,
		},
		{
			name:       "truncates multi-byte UTF-8 safely",
			body:       longUTF8,
			maxRunes:   200,
			wantPrefix: "Don’t Don’t",
			wantEllip:  true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := extractSummary(tc.body, tc.maxRunes)
			if !utf8.ValidString(got) {
				t.Fatalf("summary is invalid UTF-8: %q", got)
			}
			if !strings.HasPrefix(got, tc.wantPrefix) {
				t.Fatalf("summary = %q, want prefix %q", got, tc.wantPrefix)
			}
			if tc.wantEllip {
				if !strings.HasSuffix(got, "...") {
					t.Fatalf("summary = %q, want suffix ...", got)
				}
				if gotRunes := utf8.RuneCountInString(got); gotRunes != tc.maxRunes+3 {
					t.Fatalf("rune count = %d, want %d", gotRunes, tc.maxRunes+3)
				}
			}
		})
	}
}

func TestGenerateSlug(t *testing.T) {
	tests := []struct {
		title string
		want  string
	}{
		{title: "Hello World!", want: "hello-world"},
		{title: "Go 1.23 -- What's New?", want: "go-123-whats-new"},
		{title: "  --Leading & Trailing--  ", want: "leading-trailing"},
	}

	for _, tc := range tests {
		t.Run(tc.title, func(t *testing.T) {
			if got := generateSlug(tc.title); got != tc.want {
				t.Fatalf("generateSlug(%q) = %q, want %q", tc.title, got, tc.want)
			}
		})
	}
}

func TestEtagMatches(t *testing.T) {
	const etag = `"abcdef1234567890"`
	tests := []struct {
		name        string
		ifNoneMatch string
		want        bool
	}{
		{name: "empty", ifNoneMatch: "", want: false},
		{name: "exact", ifNoneMatch: `"abcdef1234567890"`, want: true},
		{name: "weak", ifNoneMatch: `W/"abcdef1234567890"`, want: true},
		{name: "comma separated", ifNoneMatch: `"other", W/"abcdef1234567890"`, want: true},
		{name: "wildcard", ifNoneMatch: `*`, want: true},
		{name: "mismatch", ifNoneMatch: `"000000"`, want: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := etagMatches(tc.ifNoneMatch, etag); got != tc.want {
				t.Fatalf("etagMatches(%q, %q) = %v, want %v", tc.ifNoneMatch, etag, got, tc.want)
			}
		})
	}
}

func TestGetBaseURL(t *testing.T) {
	tests := []struct {
		name   string
		tlsOn  bool
		header string
		host   string
		want   string
	}{
		{name: "plain http", host: "example.com", want: "http://example.com"},
		{name: "tls", tlsOn: true, host: "example.com", want: "https://example.com"},
		{name: "forwarded https", header: "https", host: "example.com", want: "https://example.com"},
		{name: "forwarded list", header: "https, http", host: "example.com", want: "https://example.com"},
		{name: "invalid proto ignored", header: "javascript", host: "example.com", want: "http://example.com"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.Host = tc.host
			if tc.tlsOn {
				req.TLS = &tls.ConnectionState{}
			}
			if tc.header != "" {
				req.Header.Set("X-Forwarded-Proto", tc.header)
			}
			if got := getBaseURL(req); got != tc.want {
				t.Fatalf("getBaseURL() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestRoutes(t *testing.T) {
	app, err := NewApp(5, "Custom Blog")
	if err != nil {
		t.Fatalf("NewApp failed: %v", err)
	}
	handler := app.routes()

	type rssDoc struct {
		XMLName xml.Name `xml:"rss"`
		Channel struct {
			Title string `xml:"title"`
			Link  string `xml:"link"`
			Items []struct {
				Title string `xml:"title"`
				Link  string `xml:"link"`
			} `xml:"item"`
		} `xml:"channel"`
	}

	tests := []struct {
		name           string
		method         string
		target         string
		headers        map[string]string
		wantStatus     int
		wantHeader     map[string]string
		wantNoETag     bool
		wantGzip       bool
		wantBodyEmpty  bool
		wantContains   []string
		wantNotContain []string
		checkXML       bool
	}{
		{
			name:       "index renders custom title without prism or inline year script",
			method:     http.MethodGet,
			target:     "/",
			wantStatus: http.StatusOK,
			wantHeader: map[string]string{
				"Cache-Control": cacheControlPage,
			},
			wantContains: []string{
				"Custom Blog",
				`<a class="page-link next" href="/page/2" rel="next">`,
			},
			wantNotContain: []string{
				"prism-core.min.js",
				"prism.min.css",
				"document.getElementById('year')",
			},
		},
		{
			name:          "index supports gzip",
			method:        http.MethodGet,
			target:        "/",
			headers:       map[string]string{"Accept-Encoding": "gzip, deflate"},
			wantStatus:    http.StatusOK,
			wantGzip:      true,
			wantContains:  []string{"Custom Blog"},
			wantHeader:    map[string]string{"Vary": "Accept-Encoding"},
		},
		{
			name:          "head index returns headers with empty body",
			method:        http.MethodHead,
			target:        "/",
			wantStatus:    http.StatusOK,
			wantBodyEmpty: true,
		},
		{
			name:         "page 2 prev links to root",
			method:       http.MethodGet,
			target:       "/page/2",
			wantStatus:   http.StatusOK,
			wantContains: []string{`<a class="page-link prev" href="/" rel="prev">`},
			wantNotContain: []string{
				`href="/page/1"`,
			},
		},
		{
			name:       "page 0 returns 404",
			method:     http.MethodGet,
			target:     "/page/0",
			wantStatus: http.StatusNotFound,
			wantNoETag: true,
		},
		{
			name:       "page non numeric returns 404",
			method:     http.MethodGet,
			target:     "/page/abc",
			wantStatus: http.StatusNotFound,
			wantNoETag: true,
		},
		{
			name:       "page out of range returns 404",
			method:     http.MethodGet,
			target:     "/page/999",
			wantStatus: http.StatusNotFound,
			wantNoETag: true,
		},
		{
			name:       "post with code includes deferred prism",
			method:     http.MethodGet,
			target:     "/post/crud-engineer-how-django-orm-works",
			wantStatus: http.StatusOK,
			wantContains: []string{
				"prism.min.css",
				`<script defer src="https://cdnjs.cloudflare.com/ajax/libs/prism/1.29.0/components/prism-core.min.js"></script>`,
				"Custom Blog",
			},
		},
		{
			name:       "post without code omits prism",
			method:     http.MethodGet,
			target:     "/post/a-solution-looking-for-problems",
			wantStatus: http.StatusOK,
			wantNotContain: []string{
				"prism.min.css",
				"prism-core.min.js",
			},
		},
		{
			name:         "tag route is case insensitive",
			method:       http.MethodGet,
			target:       "/tag/Go",
			wantStatus:   http.StatusOK,
			wantContains: []string{`Posts tagged "go"`},
		},
		{
			name:         "search finds matches",
			method:       http.MethodGet,
			target:       "/search?q=django",
			wantStatus:   http.StatusOK,
			wantHeader:   map[string]string{"Cache-Control": "no-store"},
			wantContains: []string{`Search results for "django"`},
		},
		{
			name:       "empty search redirects to root",
			method:     http.MethodGet,
			target:     "/search",
			wantStatus: http.StatusSeeOther,
			wantHeader: map[string]string{"Location": "/"},
		},
		{
			name:       "rss returns valid xml with forwarded https",
			method:     http.MethodGet,
			target:     "/rss",
			headers:    map[string]string{"X-Forwarded-Proto": "https"},
			wantStatus: http.StatusOK,
			wantHeader: map[string]string{
				"Content-Type":  "application/rss+xml; charset=utf-8",
				"Cache-Control": cacheControlRSS,
			},
			wantContains: []string{"https://example.com/post/"},
			checkXML:     true,
		},
		{
			name:       "index.xml returns valid xml",
			method:     http.MethodGet,
			target:     "/index.xml",
			wantStatus: http.StatusOK,
			checkXML:   true,
		},
		{
			name:       "static css served with caching and gzip",
			method:     http.MethodGet,
			target:     "/static/style.css",
			headers:    map[string]string{"Accept-Encoding": "gzip"},
			wantStatus: http.StatusOK,
			wantGzip:   true,
			wantHeader: map[string]string{
				"Cache-Control": cacheControlStatic,
			},
			wantContains: []string{"body {"},
		},
		{
			name:       "static directory listing blocked",
			method:     http.MethodGet,
			target:     "/static/",
			wantStatus: http.StatusNotFound,
			wantNoETag: true,
		},
		{
			name:       "static images directory listing blocked",
			method:     http.MethodGet,
			target:     "/static/images/",
			wantStatus: http.StatusNotFound,
			wantNoETag: true,
		},
		{
			name:         "unknown route renders 404 without ETag",
			method:       http.MethodGet,
			target:       "/nonexistent",
			wantStatus:   http.StatusNotFound,
			wantNoETag:   true,
			wantContains: []string{"404 - Page Not Found"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.target, nil)
			req.Host = "example.com"
			for k, v := range tc.headers {
				req.Header.Set(k, v)
			}

			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			res := rec.Result()
			defer res.Body.Close()

			if res.StatusCode != tc.wantStatus {
				t.Fatalf("status = %d, want %d", res.StatusCode, tc.wantStatus)
			}

			for k, v := range tc.wantHeader {
				if got := res.Header.Get(k); got != v {
					t.Fatalf("header %s = %q, want %q", k, got, v)
				}
			}

			if tc.wantNoETag && res.Header.Get("ETag") != "" {
				t.Fatalf("unexpected ETag %q on %s", res.Header.Get("ETag"), tc.target)
			}

			var bodyBytes []byte
			if tc.wantGzip {
				if got := res.Header.Get("Content-Encoding"); got != "gzip" {
					t.Fatalf("Content-Encoding = %q, want gzip", got)
				}
				gz, err := gzip.NewReader(res.Body)
				if err != nil {
					t.Fatalf("gzip.NewReader failed: %v", err)
				}
				bodyBytes, err = io.ReadAll(gz)
				_ = gz.Close()
				if err != nil {
					t.Fatalf("read gzip body failed: %v", err)
				}
			} else {
				var err error
				bodyBytes, err = io.ReadAll(res.Body)
				if err != nil {
					t.Fatalf("read body failed: %v", err)
				}
			}

			if tc.wantBodyEmpty && len(bodyBytes) != 0 {
				t.Fatalf("expected empty body, got %d bytes", len(bodyBytes))
			}

			bodyStr := string(bodyBytes)
			for _, sub := range tc.wantContains {
				if !strings.Contains(bodyStr, sub) {
					t.Fatalf("body missing %q", sub)
				}
			}
			for _, sub := range tc.wantNotContain {
				if strings.Contains(bodyStr, sub) {
					t.Fatalf("body unexpectedly contains %q", sub)
				}
			}

			if tc.checkXML {
				var doc rssDoc
				if err := xml.Unmarshal(bodyBytes, &doc); err != nil {
					t.Fatalf("invalid RSS XML: %v", err)
				}
				if doc.Channel.Title != "Custom Blog" || len(doc.Channel.Items) == 0 {
					t.Fatalf("unexpected RSS channel: %+v", doc.Channel)
				}
			}
		})
	}
}

func TestConditionalRequests304(t *testing.T) {
	app, err := NewApp(5, "Arsmp")
	if err != nil {
		t.Fatalf("NewApp failed: %v", err)
	}
	handler := app.routes()

	targets := []string{"/", "/static/style.css", "/rss"}
	for _, target := range targets {
		t.Run(target, func(t *testing.T) {
			req1 := httptest.NewRequest(http.MethodGet, target, nil)
			req1.Host = "example.com"
			rec1 := httptest.NewRecorder()
			handler.ServeHTTP(rec1, req1)

			etag := rec1.Header().Get("ETag")
			if etag == "" {
				t.Fatalf("missing ETag on %s", target)
			}

			req2 := httptest.NewRequest(http.MethodGet, target, nil)
			req2.Host = "example.com"
			req2.Header.Set("If-None-Match", etag)
			rec2 := httptest.NewRecorder()
			handler.ServeHTTP(rec2, req2)

			if rec2.Code != http.StatusNotModified {
				t.Fatalf("status = %d, want 304", rec2.Code)
			}
			if rec2.Body.Len() != 0 {
				t.Fatalf("expected empty 304 body, got %d bytes", rec2.Body.Len())
			}
		})
	}
}

func TestNormalizeMethod(t *testing.T) {
	tests := []struct {
		method string
		want   string
	}{
		{method: http.MethodGet, want: "GET"},
		{method: http.MethodHead, want: "HEAD"},
		{method: http.MethodPost, want: "POST"},
		{method: http.MethodPut, want: "PUT"},
		{method: http.MethodDelete, want: "DELETE"},
		{method: http.MethodPatch, want: "PATCH"},
		{method: http.MethodOptions, want: "OPTIONS"},
		{method: "PROPFIND", want: "OTHER"},
		{method: "FOOBAR", want: "OTHER"},
	}

	for _, tc := range tests {
		t.Run(tc.method, func(t *testing.T) {
			if got := normalizeMethod(tc.method); got != tc.want {
				t.Fatalf("normalizeMethod(%q) = %q, want %q", tc.method, got, tc.want)
			}
		})
	}
}

func TestNormalizeRoute(t *testing.T) {
	tests := []struct {
		pattern string
		want    string
	}{
		{pattern: "GET /{$}", want: "/"},
		{pattern: "GET /page/{n}", want: "/page/{n}"},
		{pattern: "GET /post/{slug}", want: "/post/{slug}"},
		{pattern: "GET /tag/{tag}", want: "/tag/{tag}"},
		{pattern: "GET /search", want: "/search"},
		{pattern: "GET /rss", want: "/rss"},
		{pattern: "GET /index.xml", want: "/index.xml"},
		{pattern: "GET /static/{path...}", want: "/static/*"},
		{pattern: "GET /", want: "/not_found"},
		{pattern: "", want: "unmatched"},
	}

	for _, tc := range tests {
		t.Run(tc.want, func(t *testing.T) {
			if got := normalizeRoute(tc.pattern); got != tc.want {
				t.Fatalf("normalizeRoute(%q) = %q, want %q", tc.pattern, got, tc.want)
			}
		})
	}
}

func TestMetricsEndpoint(t *testing.T) {
	app, err := NewApp(5, "Arsmp")
	if err != nil {
		t.Fatalf("NewApp failed: %v", err)
	}
	handler := app.routes()

	requests := []struct {
		method     string
		target     string
		wantStatus int
	}{
		{method: http.MethodGet, target: "/", wantStatus: http.StatusOK},
		{method: http.MethodGet, target: "/post/crud-engineer-how-django-orm-works", wantStatus: http.StatusOK},
		{method: http.MethodGet, target: "/nonexistent", wantStatus: http.StatusNotFound},
		{method: "PROPFIND", target: "/", wantStatus: http.StatusMethodNotAllowed},
	}

	for _, r := range requests {
		req := httptest.NewRequest(r.method, r.target, nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != r.wantStatus {
			t.Fatalf("%s %s status = %d, want %d", r.method, r.target, rec.Code, r.wantStatus)
		}
	}

	scrape := func() string {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /metrics status = %d, want 200", rec.Code)
		}
		ctype := rec.Header().Get("Content-Type")
		if !strings.Contains(ctype, "text/plain") {
			t.Fatalf("GET /metrics Content-Type = %q, want text/plain", ctype)
		}
		return rec.Body.String()
	}

	firstScrape := scrape()
	secondScrape := scrape()

	expectedMetrics := []struct {
		name string
		line string
	}{
		{name: "200 GET requests", line: `http_requests_total{code="200",method="GET",service="notes-arsmp"} 2`},
		{name: "404 GET requests", line: `http_requests_total{code="404",method="GET",service="notes-arsmp"} 1`},
		{name: "405 OTHER requests", line: `http_requests_total{code="405",method="OTHER",service="notes-arsmp"} 1`},
		{name: "post route duration count", line: `http_request_duration_seconds_count{method="GET",route="/post/{slug}",service="notes-arsmp"} 1`},
		{name: "in flight gauge zero", line: `http_requests_in_flight{service="notes-arsmp"} 0`},
		{name: "blog posts total", line: `blog_posts_total{service="notes-arsmp"} `},
		{name: "go goroutines with service label", line: `go_goroutines{service="notes-arsmp"} `},
	}

	for _, tc := range expectedMetrics {
		t.Run(tc.name, func(t *testing.T) {
			if !strings.Contains(firstScrape, tc.line) {
				t.Fatalf("first scrape missing %q\n%s", tc.line, firstScrape)
			}
			if !strings.Contains(secondScrape, tc.line) {
				t.Fatalf("second scrape changed or missing %q\n%s", tc.line, secondScrape)
			}
		})
	}
}
