package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/xml"
	"errors"
	"flag"
	"fmt"
	"html/template"
	"io/fs"
	"log"
	"mime"
	"net/http"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/yuin/goldmark"
)

//go:embed templates/*
var embeddedTemplates embed.FS

//go:embed static/*
var embeddedStatic embed.FS

//go:embed posts/*
var embeddedPosts embed.FS

const (
	defaultPerPage   = 5
	defaultPort      = ":8080"
	dateLayoutDay    = "20060102"
	dateLayoutSecond = "20060102150405"

	cacheControlPage   = "public, max-age=300, stale-while-revalidate=86400"
	cacheControlStatic = "public, max-age=86400"
	cacheControlRSS    = "public, max-age=300"
)

var filenameRe = regexp.MustCompile(`^(\d{8}|\d{14})-(.+?)\.md$`)

// PostMeta stores parsed metadata for a blog post.
type PostMeta struct {
	Title      string
	LowerTitle string
	Slug       string
	Date       time.Time
	Tags       []string
	Filename   string
}

// Post pairs post metadata with rendered HTML content.
type Post struct {
	Meta PostMeta
	HTML template.HTML
}

type pageData struct {
	Title     string
	SiteTitle string
	Year      int
	Posts     []PostMeta
	Post      Post
	Page      int
	HasPrev   bool
	HasNext   bool
	PrevURL   string
	NextURL   string
	Tag       string
	Query     string
	IsPost    bool
	Is404     bool
	IsSearch  bool
	HasCode   bool
}

type rssItem struct {
	Title       string
	Description string
	Slug        string
	PubDate     string
	Tags        []string
}

type cachedResponse struct {
	raw         []byte
	gzip        []byte
	etag        string
	contentType string
}

func newCachedResponse(contentType string, raw []byte, compress bool) cachedResponse {
	sum := sha256.Sum256(raw)
	resp := cachedResponse{
		raw:         raw,
		etag:        fmt.Sprintf("\"%x\"", sum[:8]),
		contentType: contentType,
	}

	if compress && len(raw) >= 256 {
		var buf bytes.Buffer
		gw, err := gzip.NewWriterLevel(&buf, gzip.BestCompression)
		if err == nil {
			if _, err = gw.Write(raw); err == nil {
				if err = gw.Close(); err == nil && buf.Len() < len(raw) {
					resp.gzip = buf.Bytes()
				}
			}
		}
	}

	return resp
}

func (c *cachedResponse) serve(w http.ResponseWriter, r *http.Request, status int, cacheControl string) {
	w.Header().Set("Content-Type", c.contentType)
	w.Header().Set("Cache-Control", cacheControl)

	if status == http.StatusOK {
		w.Header().Set("ETag", c.etag)
		if etagMatches(r.Header.Get("If-None-Match"), c.etag) {
			w.WriteHeader(http.StatusNotModified)
			return
		}
	}

	body := c.raw
	if len(c.gzip) > 0 {
		w.Header().Set("Vary", "Accept-Encoding")
		if acceptsGzip(r) {
			w.Header().Set("Content-Encoding", "gzip")
			body = c.gzip
		}
	}

	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		_, _ = w.Write(body)
	}
}

// App holds immutable pre-rendered pages, static assets, and search index.
type App struct {
	Posts     []PostMeta
	SiteTitle string
	Year      int
	Templates *template.Template

	indexPages   []cachedResponse
	postPages    map[string]cachedResponse
	tagPages     map[string]cachedResponse
	staticFiles  map[string]cachedResponse
	notFoundPage cachedResponse

	rssItems     []rssItem
	rssSiteTitle string
	rssLastBuild string
	rssSeed      string

	metrics *metrics
}

func main() {
	if len(os.Args) < 2 {
		runServe(nil)
		return
	}

	switch os.Args[1] {
	case "new":
		runNew(os.Args[2:])
	case "serve":
		runServe(os.Args[2:])
	default:
		runServe(os.Args[1:])
	}
}

func runNew(args []string) {
	fs := flag.NewFlagSet("new", flag.ExitOnError)
	postsDir := fs.String("posts", "posts", "Directory containing posts")
	tags := fs.String("tags", "", "Comma-separated tags")

	if err := fs.Parse(args); err != nil {
		log.Fatalf("[new] error parsing flags: %v", err)
	}

	if fs.NArg() < 1 {
		log.Fatal("[new] error: post title is required\nUsage: new [--tags tag1,tag2] <title>")
	}

	title := strings.Join(fs.Args(), " ")
	slug := generateSlug(title)
	timestamp := time.Now().Format(dateLayoutSecond)
	filename := fmt.Sprintf("%s-%s.md", timestamp, slug)
	filePath := filepath.Join(*postsDir, filename)

	tagValue := ""
	if *tags != "" {
		tagValue = *tags
	}
	content := fmt.Sprintf("title: %s\ntag: %s\n\n", title, tagValue)

	if err := os.WriteFile(filePath, []byte(content), 0644); err != nil {
		log.Fatalf("[new] error creating file: %v", err)
	}

	fmt.Printf("Created: %s\n", filePath)
}

func generateSlug(title string) string {
	slug := strings.ToLower(title)
	slug = strings.ReplaceAll(slug, " ", "-")

	var result strings.Builder
	for _, r := range slug {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
			result.WriteRune(r)
		}
	}

	slug = result.String()
	for strings.Contains(slug, "--") {
		slug = strings.ReplaceAll(slug, "--", "-")
	}

	slug = strings.Trim(slug, "-")

	return slug
}

func runServe(args []string) {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	port := fs.String("port", defaultPort, "HTTP listen address")
	perPage := fs.Int("perpage", defaultPerPage, "Post per page")
	siteTitle := fs.String("title", "Arsmp", "Site Title")
	if err := fs.Parse(args); err != nil {
		log.Fatalf("[serve] error parsing flags: %v", err)
	}

	app, err := NewApp(*perPage, *siteTitle)
	if err != nil {
		log.Fatalf("[init] error: %v", err)
	}

	srv := &http.Server{
		Addr:              *port,
		Handler:           app.routes(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			log.Printf("[server] shutdown error: %v", err)
		}
	}()

	log.Printf("[server] listening on %s ...", *port)
	log.Printf("[server] metrics available at %s/metrics", *port)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal("[server] fatal:", err)
	}
}

type loadedPost struct {
	meta    PostMeta
	html    string
	summary string
}

// NewApp loads embedded content, pre-renders and pre-compresses all static routes,
// and releases startup-only allocations before serving traffic.
func NewApp(perPage int, siteTitle string) (*App, error) {
	if perPage <= 0 {
		perPage = defaultPerPage
	}

	tpl, err := template.ParseFS(embeddedTemplates,
		"templates/layout.html",
		"templates/index.html",
		"templates/post.html",
		"templates/404.html",
	)
	if err != nil {
		return nil, fmt.Errorf("parse templates: %w", err)
	}

	now := time.Now().UTC()
	app := &App{
		SiteTitle:    siteTitle,
		Year:         now.Year(),
		Templates:    tpl,
		postPages:    make(map[string]cachedResponse),
		tagPages:     make(map[string]cachedResponse),
		staticFiles:  make(map[string]cachedResponse),
		rssSiteTitle: xmlEscape(siteTitle),
	}

	loaded, err := loadAndRenderPosts(embeddedPosts, goldmark.New())
	if err != nil {
		return nil, err
	}

	sort.Slice(loaded, func(i, j int) bool {
		return loaded[i].meta.Date.After(loaded[j].meta.Date)
	})

	posts := make([]PostMeta, len(loaded))
	tagPosts := make(map[string][]PostMeta)
	for i, item := range loaded {
		posts[i] = item.meta
		for _, tag := range item.meta.Tags {
			tagPosts[tag] = append(tagPosts[tag], item.meta)
		}
	}
	app.Posts = posts

	if err := app.prerenderPosts(loaded); err != nil {
		return nil, err
	}
	if err := app.prerenderIndexes(perPage); err != nil {
		return nil, err
	}
	if err := app.prerenderTags(tagPosts); err != nil {
		return nil, err
	}
	if err := app.prerenderNotFound(); err != nil {
		return nil, err
	}
	if err := app.loadStaticFiles(); err != nil {
		return nil, err
	}

	app.prepareRSS(loaded, now)
	app.metrics = newMetrics(len(app.Posts))

	// Reclaim startup-only Goldmark and raw markdown allocations immediately.
	runtime.GC()
	debug.FreeOSMemory()

	log.Printf("[init] loaded and pre-rendered %d posts", len(app.Posts))
	return app, nil
}

func loadAndRenderPosts(postsFS fs.FS, md goldmark.Markdown) ([]loadedPost, error) {
	entries, err := fs.ReadDir(postsFS, "posts")
	if err != nil {
		return nil, fmt.Errorf("read posts dir: %w", err)
	}

	loaded := make([]loadedPost, 0, len(entries))
	var htmlBuf bytes.Buffer

	for _, e := range entries {
		if e.IsDir() {
			continue
		}

		name := e.Name()
		m := filenameRe.FindStringSubmatch(name)
		if m == nil {
			log.Printf("[load] skip invalid filename: %s", name)
			continue
		}
		ts := m[1]
		slug := m[2]

		b, err := fs.ReadFile(postsFS, path.Join("posts", name))
		if err != nil {
			return nil, fmt.Errorf("read post %s: %w", name, err)
		}

		title, tags, body := parseMeta(string(b))
		if title == "" {
			title = deriveTitleFromSlug(slug)
		}

		t, err := parseTimestamp(ts)
		if err != nil {
			log.Printf("[load] bad timestamp: %s (%s)", ts, name)
			continue
		}

		htmlBuf.Reset()
		if err := md.Convert([]byte(body), &htmlBuf); err != nil {
			return nil, fmt.Errorf("convert markdown %s: %w", name, err)
		}

		loaded = append(loaded, loadedPost{
			meta: PostMeta{
				Title:      title,
				LowerTitle: strings.ToLower(title),
				Slug:       slug,
				Date:       t,
				Tags:       tags,
				Filename:   name,
			},
			html:    htmlBuf.String(),
			summary: extractSummary(body, 200),
		})
	}

	return loaded, nil
}

func (a *App) renderTemplate(data pageData) (cachedResponse, error) {
	var buf bytes.Buffer
	if err := a.Templates.ExecuteTemplate(&buf, "layout", data); err != nil {
		return cachedResponse{}, err
	}
	return newCachedResponse("text/html; charset=utf-8", buf.Bytes(), true), nil
}

func (a *App) prerenderPosts(loaded []loadedPost) error {
	for _, item := range loaded {
		resp, err := a.renderTemplate(pageData{
			Title:     a.SiteTitle + " · " + item.meta.Title,
			SiteTitle: a.SiteTitle,
			Year:      a.Year,
			Post: Post{
				Meta: item.meta,
				HTML: template.HTML(item.html),
			},
			IsPost:  true,
			HasCode: strings.Contains(item.html, "<code"),
		})
		if err != nil {
			return fmt.Errorf("prerender post %s: %w", item.meta.Slug, err)
		}
		a.postPages[item.meta.Slug] = resp
	}
	return nil
}

func (a *App) prerenderIndexes(perPage int) error {
	total := len(a.Posts)
	pageCount := (total + perPage - 1) / perPage
	if pageCount == 0 {
		pageCount = 1
	}

	a.indexPages = make([]cachedResponse, 0, pageCount)
	for page := 1; page <= pageCount; page++ {
		start := (page - 1) * perPage
		end := start + perPage
		if end > total {
			end = total
		}

		prevURL := "/"
		if page > 2 {
			prevURL = fmt.Sprintf("/page/%d", page-1)
		}

		resp, err := a.renderTemplate(pageData{
			Title:     a.SiteTitle,
			SiteTitle: a.SiteTitle,
			Year:      a.Year,
			Posts:     a.Posts[start:end],
			Page:      page,
			HasPrev:   page > 1,
			HasNext:   end < total,
			PrevURL:   prevURL,
			NextURL:   fmt.Sprintf("/page/%d", page+1),
		})
		if err != nil {
			return fmt.Errorf("prerender index page %d: %w", page, err)
		}
		a.indexPages = append(a.indexPages, resp)
	}
	return nil
}

func (a *App) prerenderTags(tagPosts map[string][]PostMeta) error {
	for tag, items := range tagPosts {
		resp, err := a.renderTemplate(pageData{
			Title:     fmt.Sprintf("Tag: %s · %s", tag, a.SiteTitle),
			SiteTitle: a.SiteTitle,
			Year:      a.Year,
			Posts:     items,
			Tag:       tag,
		})
		if err != nil {
			return fmt.Errorf("prerender tag %s: %w", tag, err)
		}
		a.tagPages[tag] = resp
	}
	return nil
}

func (a *App) prerenderNotFound() error {
	resp, err := a.renderTemplate(pageData{
		Title:     "Page Not Found · " + a.SiteTitle,
		SiteTitle: a.SiteTitle,
		Year:      a.Year,
		Is404:     true,
	})
	if err != nil {
		return fmt.Errorf("prerender 404: %w", err)
	}
	a.notFoundPage = resp
	return nil
}

func (a *App) loadStaticFiles() error {
	return fs.WalkDir(embeddedStatic, "static", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}

		b, err := fs.ReadFile(embeddedStatic, p)
		if err != nil {
			return err
		}

		rel := strings.TrimPrefix(p, "static/")
		ctype := mime.TypeByExtension(path.Ext(p))
		if ctype == "" {
			ctype = http.DetectContentType(b)
		}

		a.staticFiles[rel] = newCachedResponse(ctype, b, isCompressibleMIME(ctype))
		return nil
	})
}

func isCompressibleMIME(ctype string) bool {
	mediaType := strings.TrimSpace(strings.SplitN(ctype, ";", 2)[0])
	return strings.HasPrefix(mediaType, "text/") ||
		mediaType == "application/javascript" ||
		mediaType == "application/json" ||
		mediaType == "image/svg+xml" ||
		mediaType == "application/xml"
}

func (a *App) prepareRSS(loaded []loadedPost, fallback time.Time) {
	limit := len(loaded)
	if limit > 20 {
		limit = 20
	}

	lastBuild := fallback
	if len(loaded) > 0 {
		lastBuild = loaded[0].meta.Date
	}
	a.rssLastBuild = lastBuild.Format(time.RFC1123Z)

	h := sha256.New()
	_, _ = h.Write([]byte(a.SiteTitle))
	_, _ = h.Write([]byte(a.rssLastBuild))

	items := make([]rssItem, 0, limit)
	for _, p := range loaded[:limit] {
		desc := p.summary
		if desc == "" {
			desc = p.meta.Title
		}
		escapedTags := make([]string, len(p.meta.Tags))
		for i, tag := range p.meta.Tags {
			escapedTags[i] = xmlEscape(tag)
		}
		item := rssItem{
			Title:       xmlEscape(p.meta.Title),
			Description: xmlEscape(desc),
			Slug:        xmlEscape(p.meta.Slug),
			PubDate:     p.meta.Date.Format(time.RFC1123Z),
			Tags:        escapedTags,
		}
		items = append(items, item)

		_, _ = h.Write([]byte(item.Slug))
		_, _ = h.Write([]byte(item.Title))
		_, _ = h.Write([]byte(item.PubDate))
	}

	a.rssItems = items
	a.rssSeed = fmt.Sprintf("%x", h.Sum(nil)[:8])
}

func (a *App) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", a.handleIndex)
	mux.HandleFunc("GET /page/{n}", a.handleIndexPage)
	mux.HandleFunc("GET /post/{slug}", a.handlePost)
	mux.HandleFunc("GET /tag/{tag}", a.handleTag)
	mux.HandleFunc("GET /search", a.handleSearch)
	mux.HandleFunc("GET /rss", a.handleRSS)
	mux.HandleFunc("GET /index.xml", a.handleRSS)
	mux.HandleFunc("GET /static/{path...}", a.handleStatic)
	mux.Handle("GET /metrics", a.metrics.handler())
	mux.HandleFunc("GET /", a.handleNotFound)
	return a.metrics.middleware(mux)
}

func (a *App) handleIndex(w http.ResponseWriter, r *http.Request) {
	a.indexPages[0].serve(w, r, http.StatusOK, cacheControlPage)
}

func (a *App) handleIndexPage(w http.ResponseWriter, r *http.Request) {
	n, err := strconv.Atoi(r.PathValue("n"))
	if err != nil || n < 1 || n > len(a.indexPages) {
		a.handleNotFound(w, r)
		return
	}
	a.indexPages[n-1].serve(w, r, http.StatusOK, cacheControlPage)
}

func (a *App) handlePost(w http.ResponseWriter, r *http.Request) {
	resp, ok := a.postPages[r.PathValue("slug")]
	if !ok {
		a.handleNotFound(w, r)
		return
	}
	resp.serve(w, r, http.StatusOK, cacheControlPage)
}

func (a *App) handleTag(w http.ResponseWriter, r *http.Request) {
	tag := strings.ToLower(r.PathValue("tag"))
	resp, ok := a.tagPages[tag]
	if !ok {
		a.handleNotFound(w, r)
		return
	}
	resp.serve(w, r, http.StatusOK, cacheControlPage)
}

func (a *App) handleStatic(w http.ResponseWriter, r *http.Request) {
	resp, ok := a.staticFiles[r.PathValue("path")]
	if !ok {
		a.handleNotFound(w, r)
		return
	}
	resp.serve(w, r, http.StatusOK, cacheControlStatic)
}

func (a *App) handleNotFound(w http.ResponseWriter, r *http.Request) {
	a.notFoundPage.serve(w, r, http.StatusNotFound, "no-cache")
}

func (a *App) handleSearch(w http.ResponseWriter, r *http.Request) {
	q := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("q")))
	if q == "" {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}

	var results []PostMeta
	for _, p := range a.Posts {
		if strings.Contains(p.LowerTitle, q) {
			results = append(results, p)
			continue
		}
		for _, tag := range p.Tags {
			if strings.Contains(tag, q) {
				results = append(results, p)
				break
			}
		}
	}

	var buf bytes.Buffer
	err := a.Templates.ExecuteTemplate(&buf, "layout", pageData{
		Title:     fmt.Sprintf("Search: %s", q),
		SiteTitle: a.SiteTitle,
		Year:      a.Year,
		Posts:     results,
		Query:     q,
		IsSearch:  true,
	})
	if err != nil {
		log.Printf("[search] render error: %s: %v", q, err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Length", strconv.Itoa(buf.Len()))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(buf.Bytes())
	}
}

func (a *App) handleRSS(w http.ResponseWriter, r *http.Request) {
	baseURL := getBaseURL(r)
	sum := sha256.Sum256([]byte(a.rssSeed + "|" + baseURL))
	etag := fmt.Sprintf("\"%x\"", sum[:8])

	w.Header().Set("Content-Type", "application/rss+xml; charset=utf-8")
	w.Header().Set("Cache-Control", cacheControlRSS)
	w.Header().Set("ETag", etag)

	if etagMatches(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}

	escapedBase := xmlEscape(baseURL)
	var buf bytes.Buffer
	buf.Grow(4096)

	fmt.Fprintf(&buf, `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0" xmlns:atom="http://www.w3.org/2005/Atom">
  <channel>
    <title>%s</title>
    <description>Latest posts from %s</description>
    <link>%s</link>
    <atom:link href="%s/rss" rel="self" type="application/rss+xml"/>
    <lastBuildDate>%s</lastBuildDate>
    <language>en-us</language>`,
		a.rssSiteTitle,
		a.rssSiteTitle,
		escapedBase,
		escapedBase,
		a.rssLastBuild,
	)

	for _, item := range a.rssItems {
		fmt.Fprintf(&buf, `
    <item>
      <title>%s</title>
      <description>%s</description>
      <link>%s/post/%s</link>
      <guid>%s/post/%s</guid>
      <pubDate>%s</pubDate>`,
			item.Title,
			item.Description,
			escapedBase,
			item.Slug,
			escapedBase,
			item.Slug,
			item.PubDate,
		)
		for _, tag := range item.Tags {
			fmt.Fprintf(&buf, `
      <category>%s</category>`, tag)
		}
		buf.WriteString(`
    </item>`)
	}

	buf.WriteString(`
  </channel>
</rss>`)

	w.Header().Set("Content-Length", strconv.Itoa(buf.Len()))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(buf.Bytes())
	}
}

func parseMeta(raw string) (title string, tags []string, body string) {
	lines := strings.Split(raw, "\n")
	contentStart := 0
	for i, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			contentStart = i + 1
			break
		}
		if strings.HasPrefix(line, "title:") {
			title = strings.TrimSpace(strings.TrimPrefix(line, "title:"))
		} else if strings.HasPrefix(line, "tag:") {
			tagStr := strings.TrimSpace(strings.TrimPrefix(line, "tag:"))
			parts := strings.Split(tagStr, ",")
			for _, p := range parts {
				t := strings.ToLower(strings.TrimSpace(p))
				if t != "" {
					tags = append(tags, t)
				}
			}
		}
	}
	body = strings.Join(lines[contentStart:], "\n")
	return
}

func parseTimestamp(s string) (time.Time, error) {
	switch len(s) {
	case 8:
		return time.Parse(dateLayoutDay, s)
	case 14:
		return time.Parse(dateLayoutSecond, s)
	default:
		return time.Time{}, errors.New("invalid timestamp length")
	}
}

func deriveTitleFromSlug(slug string) string {
	parts := strings.Split(slug, "-")
	for i, p := range parts {
		if p == "" {
			continue
		}
		parts[i] = strings.ToUpper(p[:1]) + p[1:]
	}
	return strings.Join(parts, " ")
}

func extractSummary(body string, maxRunes int) string {
	var sb strings.Builder
	runeCount := 0
	inCodeBlock := false

	for _, rawLine := range strings.Split(body, "\n") {
		line := strings.TrimSpace(rawLine)
		if strings.HasPrefix(line, "```") {
			inCodeBlock = !inCodeBlock
			continue
		}
		if inCodeBlock || line == "" || strings.HasPrefix(line, "#") {
			continue
		}

		line = strings.ReplaceAll(line, "**", "")
		line = strings.ReplaceAll(line, "*", "")
		line = strings.ReplaceAll(line, "`", "")
		if line == "" {
			continue
		}

		if sb.Len() > 0 {
			sb.WriteByte(' ')
			runeCount++
		}
		sb.WriteString(line)
		runeCount += utf8.RuneCountInString(line)
		if runeCount > maxRunes {
			break
		}
	}

	s := sb.String()
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}

	runes := []rune(s)
	return string(runes[:maxRunes]) + "..."
}

func xmlEscape(s string) string {
	var buf bytes.Buffer
	_ = xml.EscapeText(&buf, []byte(s))
	return buf.String()
}

func acceptsGzip(r *http.Request) bool {
	return strings.Contains(r.Header.Get("Accept-Encoding"), "gzip")
}

func etagMatches(ifNoneMatch, etag string) bool {
	if ifNoneMatch == "" {
		return false
	}
	for _, part := range strings.Split(ifNoneMatch, ",") {
		candidate := strings.TrimSpace(part)
		if candidate == "*" {
			return true
		}
		candidate = strings.TrimPrefix(candidate, "W/")
		if candidate == etag {
			return true
		}
	}
	return false
}

func getBaseURL(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	if forwarded := r.Header.Get("X-Forwarded-Proto"); forwarded != "" {
		first := strings.ToLower(strings.TrimSpace(strings.SplitN(forwarded, ",", 2)[0]))
		if first == "http" || first == "https" {
			scheme = first
		}
	}
	return fmt.Sprintf("%s://%s", scheme, r.Host)
}
