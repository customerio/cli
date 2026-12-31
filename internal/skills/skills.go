package skills

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/customerio/cli/internal/ciohome"
	"github.com/customerio/cli/internal/filelock"
	"github.com/customerio/cli/internal/harness"
	"github.com/customerio/cli/internal/runreport"
	"github.com/customerio/cli/internal/useragent"
)

const (
	defaultSkillsTTL   = 5 * time.Minute
	defaultBaseURL     = "https://us.fly.customer.io"
	skillsCacheName    = "skills"
	skillsCacheFile    = "skills.json"
	metaFileName       = "meta.json"
	cacheDirMode       = 0700
	skillsDownloadSize = 10 << 20 // 10MB max
	skillsEndpointPath = "/v1/agent/skills"
)

// Skill represents a single skill in the response.
type Skill struct {
	Path        string            `json:"path"`
	Name        string            `json:"name"`
	Description string            `json:"description"`
	Content     string            `json:"content"`
	Files       map[string]string `json:"files"`
}

// SortedFiles returns the skill's sub-file names in stable alphabetical order.
// Plan scoping is resolved server-side: out-of-scope files are already omitted
// from Files (GET /v1/agent/skills), so the CLI lists and reads whatever it
// receives.
func (s Skill) SortedFiles() []string {
	names := make([]string, 0, len(s.Files))
	for name := range s.Files {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// Index returns the skill's routing index: its authored Content if present,
// otherwise an index synthesized from each sub-file's frontmatter description.
// A skill with no SKILL.md serves an empty Content, so the index is the single
// source of routing truth built from the files themselves.
func (s Skill) Index() string {
	if s.Content != "" {
		return s.Content
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "# %s\n\n%s\n\n", s.Name, s.Description)
	fmt.Fprintf(&sb, "Read the file matching the task (`cio skills read %s/<file>`):\n\n", s.Path)
	for _, name := range s.SortedFiles() {
		desc := FrontmatterDescription(s.Files[name])
		if desc == "" {
			fmt.Fprintf(&sb, "- **%s**\n", name)
			continue
		}
		fmt.Fprintf(&sb, "- **%s** - %s\n", name, desc)
	}
	return sb.String()
}

// FrontmatterDescription extracts the `description:` value from a file's YAML
// frontmatter. Handles single-line values and folded (`>`) blocks, where the
// value continues on indented lines. Returns "" when there is no frontmatter
// or no description.
func FrontmatterDescription(raw string) string {
	const delim = "---\n"
	if !strings.HasPrefix(raw, delim) {
		return ""
	}
	rest := raw[len(delim):]
	end := strings.Index(rest, "\n---")
	if end < 0 {
		return ""
	}
	lines := strings.Split(rest[:end], "\n")
	for i, line := range lines {
		val, ok := strings.CutPrefix(line, "description:")
		if !ok {
			continue
		}
		val = strings.TrimSpace(val)
		if val != ">" && val != "" {
			return val
		}
		// Folded block: join the following indented lines.
		var parts []string
		for _, cont := range lines[i+1:] {
			if cont == "" || (cont[0] != ' ' && cont[0] != '\t') {
				break
			}
			parts = append(parts, strings.TrimSpace(cont))
		}
		return strings.Join(parts, " ")
	}
	return ""
}

// Plan is the account plan the server scoped the bundle to.
type Plan struct {
	Type string `json:"type"`
	Name string `json:"name"`
}

// SkillsResponse is the full response from GET /v1/agent/skills.
type SkillsResponse struct {
	Prompt  string   `json:"prompt"`
	Plan    *Plan    `json:"plan,omitempty"` // nil when the server couldn't resolve the account's plan
	Skills  []Skill  `json:"skills"`
	Notices []string `json:"notices,omitempty"`
	Cached  bool     `json:"-"` // no request was made, so a caller can revalidate a miss
}

// LoadOptions configures skills loading behavior.
type LoadOptions struct {
	// BaseURL is the API base URL for downloading skills.
	BaseURL string
	// ForceRefresh bypasses TTL and re-downloads with ETag validation.
	ForceRefresh bool
	// CacheDir overrides the cache directory (for testing).
	CacheDir string
	// TTL overrides the cache TTL (default: 5m, env: CIO_SKILLS_TTL).
	TTL time.Duration
	// HTTPClient overrides the HTTP client (for testing).
	HTTPClient *http.Client
	// AccessToken, when set, is sent as a Bearer token so the server scopes the
	// bundle to the account's plan (out-of-scope files flagged). Empty fetches
	// the full, unscoped bundle.
	AccessToken string
	// CacheScope identifies the account the cache entry belongs to (e.g. the
	// account ID), so a scoped bundle is never reused across accounts. Empty for
	// an unauthenticated fetch. The token itself is unsuitable as a key — the
	// access token rotates, the scope is stable per account.
	CacheScope string
}

type skillsMeta struct {
	ETag      string    `json:"etag,omitempty"`
	FetchedAt time.Time `json:"fetched_at"`
	Size      int64     `json:"size"`
	// UserAgent is the User-Agent the cached bundle was fetched with. The
	// response varies by User-Agent (the server tailors content to the CLI
	// version), so a different one — e.g. after a CLI upgrade — must not reuse
	// this cache entry.
	UserAgent string `json:"user_agent,omitempty"`
	// Scope is the account scope the cached bundle was fetched for (see
	// LoadOptions.CacheScope). The response is plan-scoped to the caller, so a
	// bundle fetched for one account — or anonymously ("") — must not be reused
	// for another.
	Scope string `json:"scope,omitempty"`
}

func (o *LoadOptions) resolveBaseURL() string {
	if o.BaseURL != "" {
		return o.BaseURL
	}
	return defaultBaseURL
}

func (o *LoadOptions) resolveCacheDir() (string, error) {
	if o.CacheDir != "" {
		return o.CacheDir, nil
	}
	return ciohome.CacheDir(skillsCacheName)
}

func (o *LoadOptions) resolveTTL() time.Duration {
	if o.TTL > 0 {
		return o.TTL
	}
	if v := os.Getenv("CIO_SKILLS_TTL"); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			return d
		}
	}
	return defaultSkillsTTL
}

func (o *LoadOptions) resolveHTTPClient() *http.Client {
	if o.HTTPClient != nil {
		return o.HTTPClient
	}
	return &http.Client{Timeout: 30 * time.Second}
}

// lockCacheDir acquires an exclusive file lock on the cache directory.
func lockCacheDir(cacheDir string) (unlock func(), err error) {
	lockPath := filepath.Join(cacheDir, "skills.lock")
	unlock, err = filelock.Lock(lockPath, 0600)
	if err != nil {
		return nil, fmt.Errorf("acquire lock: %w", err)
	}

	return unlock, nil
}

// EnsureSkills returns the cached skills response, downloading if stale or missing.
func EnsureSkills(ctx context.Context, opts LoadOptions) (*SkillsResponse, error) {
	cacheDir, err := opts.resolveCacheDir()
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(cacheDir, cacheDirMode); err != nil {
		return nil, fmt.Errorf("create cache dir: %w", err)
	}

	unlock, err := lockCacheDir(cacheDir)
	if err != nil {
		return nil, err
	}
	defer unlock()

	meta := readMeta(cacheDir)
	baseURL := opts.resolveBaseURL()
	ttl := opts.resolveTTL()
	httpClient := opts.resolveHTTPClient()

	data, cached, err := ensureSkillsData(ctx, httpClient, cacheDir, baseURL, useragent.Get(), opts.AccessToken, opts.CacheScope, meta, ttl, opts.ForceRefresh)
	if err != nil {
		return nil, err
	}

	var resp SkillsResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("parse skills response: %w", err)
	}
	resp.Cached = cached
	return &resp, nil
}

// FetchPlan returns the plan the server scopes the caller's skills to, or nil
// when it couldn't resolve one. It asks for the bundle without file contents and
// skips the cache, so the answer is current and never waits on another download.
func FetchPlan(ctx context.Context, opts LoadOptions) (*Plan, error) {
	url := opts.resolveBaseURL() + skillsEndpointPath + "?content=false"
	data, _, err := downloadSkills(ctx, opts.resolveHTTPClient(), url, useragent.Get(), opts.AccessToken, "")
	if err != nil {
		return nil, err
	}
	var resp SkillsResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("parse skills response: %w", err)
	}
	return resp.Plan, nil
}

func ensureSkillsData(
	ctx context.Context,
	httpClient *http.Client,
	cacheDir, baseURL, userAgent, accessToken, scope string,
	meta *skillsMeta,
	ttl time.Duration,
	forceRefresh bool,
) (data []byte, cached bool, err error) {
	cachedPath := filepath.Join(cacheDir, skillsCacheFile)

	// Cache is fresh only when it was fetched with this User-Agent and account
	// scope — the response varies by both, so a UA change (e.g. a CLI upgrade)
	// or an account switch is a miss.
	sameVariant := meta.UserAgent == userAgent && meta.Scope == scope
	if !forceRefresh && meta.ETag != "" && sameVariant && time.Since(meta.FetchedAt) < ttl {
		data, err := os.ReadFile(cachedPath)
		if err == nil {
			return data, true, nil
		}
		// Cache file missing/corrupt — fall through to download.
	}

	// Conditional request, but only revalidate against the cached ETag when the
	// cached entry is for this UA and scope; a different variant must fetch its
	// own rather than risk a 304 onto the wrong cached one.
	conditionalETag := meta.ETag
	if !sameVariant {
		conditionalETag = ""
	}

	url := baseURL + skillsEndpointPath
	newData, newETag, dlErr := downloadSkills(ctx, httpClient, url, userAgent, accessToken, conditionalETag)
	if dlErr != nil {
		// Try stale cache on download failure, but only when it's this variant —
		// serving another account's scoped bundle would be wrong.
		if sameVariant {
			data, readErr := os.ReadFile(cachedPath)
			if readErr == nil {
				fmt.Fprintf(os.Stderr, "warning: using stale cached skills (download failed: %v)\n", dlErr)
				return data, false, nil
			}
		}
		return nil, false, dlErr
	}

	if newData == nil {
		// 304 Not Modified — update timestamp, read from cache.
		meta.FetchedAt = time.Now().UTC()
		meta.UserAgent = userAgent
		meta.Scope = scope
		if err := writeMeta(cacheDir, meta); err != nil {
			fmt.Fprintf(os.Stderr, "warning: failed to write skills cache metadata: %v\n", err)
		}
		data, err := os.ReadFile(cachedPath)
		if err != nil {
			return nil, false, fmt.Errorf("cache file missing after 304: %w", err)
		}
		return data, false, nil
	}

	// Got new data — write to cache.
	if err := writeAtomic(cacheDir, skillsCacheFile, newData); err != nil {
		return nil, false, fmt.Errorf("write cache: %w", err)
	}

	meta.ETag = newETag
	meta.FetchedAt = time.Now().UTC()
	meta.Size = int64(len(newData))
	meta.UserAgent = userAgent
	meta.Scope = scope
	if err := writeMeta(cacheDir, meta); err != nil {
		fmt.Fprintf(os.Stderr, "warning: failed to write skills cache metadata: %v\n", err)
	}

	return newData, false, nil
}

func downloadSkills(ctx context.Context, httpClient *http.Client, url, userAgent, accessToken, etag string) (data []byte, newETag string, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", userAgent)
	harness.SetSessionHeader(req.Header)
	// Authenticated fetches get a bundle scoped to the account's plan; the
	// endpoint also serves unauthenticated callers (the full, unscoped bundle).
	if accessToken != "" {
		req.Header.Set("Authorization", "Bearer "+accessToken)
	}
	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}

	resp, err := runreport.Do(httpClient, req)
	if err != nil {
		return nil, "", fmt.Errorf("fetch %s: %w", url, err)
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusNotModified:
		return nil, "", nil
	case http.StatusOK:
		body, err := io.ReadAll(io.LimitReader(resp.Body, skillsDownloadSize))
		if err != nil {
			return nil, "", runreport.ReadFailure(fmt.Errorf("read response from %s: %w", url, err), resp.StatusCode)
		}
		return body, resp.Header.Get("ETag"), nil
	default:
		return nil, "", runreport.WithHTTPStatus(fmt.Errorf("HTTP %d from %s", resp.StatusCode, url), resp.StatusCode)
	}
}

// CacheETag returns the ETag of the currently cached skills, or "" if no cache exists.
// Useful for testing.
func CacheETag(opts LoadOptions) string {
	cacheDir, err := opts.resolveCacheDir()
	if err != nil {
		return ""
	}
	meta := readMeta(cacheDir)
	return meta.ETag
}

// writeAtomic writes data atomically using temp file + rename.
func writeAtomic(dir, filename string, data []byte) error {
	tmp, err := os.CreateTemp(dir, filename+".tmp.*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()

	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return err
	}

	return os.Rename(tmpName, filepath.Join(dir, filename))
}

func readMeta(cacheDir string) *skillsMeta {
	path := filepath.Join(cacheDir, metaFileName)
	data, err := os.ReadFile(path)
	if err != nil {
		return &skillsMeta{}
	}

	var meta skillsMeta
	if err := json.Unmarshal(data, &meta); err != nil {
		return &skillsMeta{}
	}
	return &meta
}

func writeMeta(cacheDir string, meta *skillsMeta) error {
	data, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return writeAtomic(cacheDir, metaFileName, data)
}

// ComputeETag computes a SHA-256 ETag for the given data.
func ComputeETag(data []byte) string {
	h := sha256.Sum256(data)
	return `"` + hex.EncodeToString(h[:]) + `"`
}
