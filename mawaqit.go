package main

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
)

const (
	defaultMawaqitSiteURL = "https://mawaqit.net"
	defaultMawaqitAPIURL  = "https://mawaqit.net/api"

	// Key used by mawaqit.net to obfuscate the public mosque page payload.
	// It is discovered again from the frontend bundle if mawaqit.net rotates it.
	defaultPayloadKey = "k3Yq9vT2mW8xR4pL7nB1cZ6hJ0sD5fGa"
)

var (
	mosqueUUIDRe    = regexp.MustCompile(`/mosque/([0-9a-fA-F-]{36})(?:/|"|$)`)
	screenPayloadRe = regexp.MustCompile(`(?s)<script[^>]*id="screen-payload"[^>]*>(.*?)</script>`)
	ogTitleRe       = regexp.MustCompile(`(?is)<meta[^>]*(?:property|name)="(?:og:title|twitter:title)"[^>]*content="([^"]*)"`)
	titleRe         = regexp.MustCompile(`(?is)<title>(.*?)</title>`)
	scriptSrcRe     = regexp.MustCompile(`<script[^>]+src="([^"]+)"`)
	payloadKeyRe    = regexp.MustCompile(`"([A-Za-z0-9]{32})"`)
)

type MosqueSearchResult struct {
	Slug         string `json:"slug"`
	Label        string `json:"label"`
	Localisation string `json:"localisation"`
}

// Calendar is [12]map[string][]string — list of months, each month is a map
// from day number (string like "1", "2", ...) to 6 prayer time strings
// (or 7 for mosques displaying Imsak, in which case the first is dropped).
type MawaqitResponse struct {
	RawData struct {
		Name     string                       `json:"name"`
		Calendar []map[string]json.RawMessage `json:"calendar"`
		Jumua    string                       `json:"jumua"`
		Jumua2   *string                      `json:"jumua2"`
		Jumua3   *string                      `json:"jumua3"`
	} `json:"rawdata"`
}

// GetDayTimes returns the 6 prayer times for a given month (0-indexed) and day (1-indexed).
func (r *MawaqitResponse) GetDayTimes(month, day int) ([]string, error) {
	if month < 0 || month >= len(r.RawData.Calendar) {
		return nil, fmt.Errorf("month %d out of range (calendar has %d months)", month, len(r.RawData.Calendar))
	}
	dayStr := fmt.Sprintf("%d", day)
	raw, ok := r.RawData.Calendar[month][dayStr]
	if !ok {
		return nil, fmt.Errorf("day %d not found in month %d", month, day)
	}
	var times []string
	if err := json.Unmarshal(raw, &times); err != nil {
		return nil, fmt.Errorf("parse times for month %d day %d: %w", month, day, err)
	}
	// Mosques displaying Sabah and Imsak have 7 times a day:
	// Imsak, Sabah (Fajr), Shuruq, Dhuhr, Asr, Maghrib, Isha.
	if len(times) == 7 {
		times = times[1:]
	}
	if len(times) < 6 {
		return nil, fmt.Errorf("expected 6 prayer times, got %d", len(times))
	}
	return times[:6], nil
}

// staleCacheRetention is how long an expired calendar entry is kept so prayer
// times can still be served for the following days if the API is unavailable.
const staleCacheRetention = 7 * 24 * time.Hour

type cacheEntry struct {
	data       *MawaqitResponse
	expiresAt  time.Time
	staleUntil time.Time
}

type MawaqitClient struct {
	apiBaseURL string
	siteURL    string
	token      string
	email      string
	password   string

	httpClient *http.Client

	mu         sync.RWMutex
	cache      map[string]cacheEntry
	uuidCache  map[string]string
	payloadKey string

	authMu  sync.Mutex
	nowFunc func() time.Time
}

func NewMawaqitClient(apiBaseURL, token, email, password string) *MawaqitClient {
	if apiBaseURL == "" {
		apiBaseURL = defaultMawaqitAPIURL
	}
	return &MawaqitClient{
		apiBaseURL: strings.TrimRight(apiBaseURL, "/"),
		siteURL:    defaultMawaqitSiteURL,
		token:      token,
		email:      email,
		password:   password,
		httpClient: &http.Client{Timeout: 15 * time.Second},
		cache:      make(map[string]cacheEntry),
		uuidCache:  make(map[string]string),
		nowFunc:    time.Now,
	}
}

// midnightExpiry returns midnight local time (start of the next day) in the given timezone.
// Falls back to 1 hour from now if the timezone cannot be loaded.
func (c *MawaqitClient) midnightExpiry(timezone string) time.Time {
	now := c.nowFunc()
	loc, err := time.LoadLocation(timezone)
	if err != nil {
		return now.Add(time.Hour)
	}
	nowLocal := now.In(loc)
	midnight := time.Date(nowLocal.Year(), nowLocal.Month(), nowLocal.Day()+1,
		0, 0, 0, 0, loc)
	return midnight.In(time.UTC)
}

// GetMosqueData returns mosque prayer data, using a cache that expires at midnight local time.
// It prefers the official MAWAQIT API (the one used by the Home Assistant integration)
// and falls back to decoding the public mosque page payload when no API token is configured.
func (c *MawaqitClient) GetMosqueData(slug string, timezone string) (*MawaqitResponse, error) {
	now := c.nowFunc()
	c.mu.RLock()
	entry, hasEntry := c.cache[slug]
	c.mu.RUnlock()

	if hasEntry && now.Before(entry.expiresAt) {
		mawaqitAPICacheHitsTotal.WithLabelValues(slug).Inc()
		log.Debug().Str("slug", slug).Msg("mawaqit cache hit")
		return entry.data, nil
	}

	mawaqitAPICallsTotal.WithLabelValues(slug).Inc()
	log.Info().Str("slug", slug).Msg("fetching mawaqit data")

	data, officialErr := c.fetchOfficial(slug)
	if officialErr != nil || data == nil {
		mawaqitAPIUp.Set(0)
		if officialErr == nil {
			officialErr = fmt.Errorf("official mawaqit API returned no data")
		}
	} else {
		mawaqitAPIUp.Set(1)
	}
	if data == nil {
		var fallbackErr error
		data, fallbackErr = c.fetchFromPage(slug)
		if fallbackErr != nil {
			mawaqitAPIErrorsTotal.WithLabelValues(slug).Inc()
			if hasEntry && now.Before(entry.staleUntil) {
				log.Warn().
					Err(fallbackErr).
					Str("slug", slug).
					Time("stale_until", entry.staleUntil).
					Msg("mawaqit fetch failed, serving stale cached data")
				return entry.data, nil
			}
			if officialErr != nil {
				return nil, fmt.Errorf("official mawaqit API: %v; page fallback: %w", officialErr, fallbackErr)
			}
			return nil, fallbackErr
		}
		if officialErr != nil {
			log.Warn().Err(officialErr).Str("slug", slug).Msg("official mawaqit API failed, using public page data")
		}
	}

	expiry := c.midnightExpiry(timezone)

	c.mu.Lock()
	c.cache[slug] = cacheEntry{
		data:       data,
		expiresAt:  expiry,
		staleUntil: expiry.Add(staleCacheRetention),
	}
	c.mu.Unlock()

	return data, nil
}

// apiToken returns the configured token, or logs in with the configured
// credentials to obtain one. Returns an error when no credentials are configured.
func (c *MawaqitClient) apiToken() (string, error) {
	c.authMu.Lock()
	defer c.authMu.Unlock()

	if c.token != "" {
		return c.token, nil
	}
	if c.email == "" || c.password == "" {
		return "", fmt.Errorf("no MAWAQIT_API_TOKEN or MAWAQIT_EMAIL/MAWAQIT_PASSWORD configured")
	}

	req, err := http.NewRequest(http.MethodPost, c.apiBaseURL+"/2.0/me", nil)
	if err != nil {
		return "", fmt.Errorf("build login request: %w", err)
	}
	req.SetBasicAuth(c.email, c.password)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "trmnl-mawaqit")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("mawaqit login: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return "", fmt.Errorf("mawaqit login returned %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var account struct {
		APIAccessToken string `json:"apiAccessToken"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&account); err != nil {
		return "", fmt.Errorf("decode mawaqit login response: %w", err)
	}
	if account.APIAccessToken == "" {
		return "", fmt.Errorf("mawaqit login returned an empty API token")
	}
	c.token = account.APIAccessToken
	return c.token, nil
}

func (c *MawaqitClient) apiGet(path string, query url.Values, out any) error {
	token, err := c.apiToken()
	if err != nil {
		return err
	}
	u := c.apiBaseURL + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	req, err := http.NewRequest(http.MethodGet, u, nil)
	if err != nil {
		return fmt.Errorf("build mawaqit request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "trmnl-mawaqit")
	req.Header.Set("Api-Access-Token", token)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("mawaqit API request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("mawaqit API returned %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("decode mawaqit response: %w", err)
	}
	return nil
}

func (c *MawaqitClient) fetchOfficial(slug string) (*MawaqitResponse, error) {
	token, err := c.apiToken()
	if err != nil {
		return nil, err
	}
	_ = token

	uuid, err := c.resolveSlugUUID(slug)
	if err != nil {
		return nil, err
	}

	var resp officialPrayerTimes
	if err := c.apiGet("/2.0/mosque/"+url.PathEscape(uuid)+"/prayer-times", nil, &resp); err != nil {
		return nil, err
	}
	return officialToMawaqitResponse(&resp)
}

type officialPrayerTimes struct {
	UUID     string                     `json:"uuid"`
	Name     string                     `json:"name"`
	Label    string                     `json:"label"`
	Timezone string                     `json:"timezone"`
	Calendar []map[string][]string      `json:"calendar"`
	Jumua    *string                    `json:"jumua"`
	Jumua2   *string                    `json:"jumua2"`
	Jumua3   *string                    `json:"jumua3"`
	Extra    map[string]json.RawMessage `json:"-"`
}

// resolveSlugUUID maps a public mosque slug to its UUID by reading the
// mawaqit.net mosque page. The mapping is cached in memory.
func (c *MawaqitClient) resolveSlugUUID(slug string) (string, error) {
	c.mu.RLock()
	uuid, ok := c.uuidCache[slug]
	c.mu.RUnlock()
	if ok {
		return uuid, nil
	}

	page, err := c.fetchPage(slug)
	if err != nil {
		return "", err
	}
	m := mosqueUUIDRe.FindStringSubmatch(page)
	if len(m) != 2 {
		return "", fmt.Errorf("mosque UUID not found in page for slug %q", slug)
	}
	uuid = m[1]

	c.mu.Lock()
	c.uuidCache[slug] = uuid
	c.mu.Unlock()
	return uuid, nil
}

func (c *MawaqitClient) fetchPage(slug string) (string, error) {
	pageURL := fmt.Sprintf("%s/fr/%s", c.siteURL, url.PathEscape(slug))
	req, err := http.NewRequest(http.MethodGet, pageURL, nil)
	if err != nil {
		return "", fmt.Errorf("build mosque page request: %w", err)
	}
	req.Header.Set("Accept", "text/html,application/xhtml+xml")
	req.Header.Set("Accept-Language", "fr-FR,fr;q=0.9,en;q=0.8")
	req.Header.Set("User-Agent", "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/122.0.0.0 Safari/537.36")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("fetch mosque page: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return "", fmt.Errorf("mawaqit page returned %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("read mosque page: %w", err)
	}
	return string(body), nil
}

type pagePayload struct {
	Name     string                `json:"name"`
	Calendar []map[string][]string `json:"calendar"`
	Jumua    *string               `json:"jumua"`
	Jumua2   *string               `json:"jumua2"`
	Jumua3   *string               `json:"jumua3"`
}

// fetchFromPage decodes the encrypted payload embedded in the public mosque page.
// This is the same data the old unofficial mawaqit-api scraped, and is used only
// as a fallback when the official API cannot be called.
func (c *MawaqitClient) fetchFromPage(slug string) (*MawaqitResponse, error) {
	page, err := c.fetchPage(slug)
	if err != nil {
		return nil, err
	}
	return c.parsePage(slug, page)
}

func (c *MawaqitClient) parsePage(slug, page string) (*MawaqitResponse, error) {
	m := screenPayloadRe.FindStringSubmatch(page)
	if len(m) != 2 {
		return nil, fmt.Errorf("screen-payload script not found for slug %q", slug)
	}

	key := c.currentPayloadKey()
	plain, err := decodeScreenPayload(m[1], key)
	if err != nil {
		// The key may have been rotated: try to discover it from the JS bundle.
		if discovered := c.discoverPayloadKey(page); discovered != "" && discovered != key {
			c.mu.Lock()
			c.payloadKey = discovered
			c.mu.Unlock()
			plain, err = decodeScreenPayload(m[1], discovered)
		}
		if err != nil {
			return nil, fmt.Errorf("decode screen payload for slug %q: %w", slug, err)
		}
	}

	var payload pagePayload
	if err := json.Unmarshal(plain, &payload); err != nil {
		return nil, fmt.Errorf("parse screen payload for slug %q: %w", slug, err)
	}
	name := extractPageName(page)
	if name == "" {
		name = payload.Name
	}
	if name == "" {
		name = slug
	}
	return buildMawaqitResponse(name, payload.Calendar, payload.Jumua, payload.Jumua2, payload.Jumua3)
}

func (c *MawaqitClient) currentPayloadKey() string {
	c.mu.RLock()
	key := c.payloadKey
	c.mu.RUnlock()
	if key == "" {
		return defaultPayloadKey
	}
	return key
}

func decodeScreenPayload(payload, key string) ([]byte, error) {
	if len(key) != 32 {
		return nil, fmt.Errorf("invalid payload key length %d", len(key))
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(payload))
	if err != nil {
		return nil, fmt.Errorf("base64: %w", err)
	}
	if len(raw) <= 16 {
		return nil, fmt.Errorf("screen payload too short")
	}
	iv := raw[:16]
	body := raw[16:]
	kb := []byte(key)
	plain := make([]byte, len(body))
	for i := range body {
		plain[i] = body[i] ^ iv[i%16] ^ kb[i%32]
	}
	return plain, nil
}

func (c *MawaqitClient) discoverPayloadKey(page string) string {
	matches := scriptSrcRe.FindAllStringSubmatch(page, -1)
	for _, m := range matches {
		src := m[1]
		if !strings.Contains(src, "/build/") {
			continue
		}
		jsURL := src
		if strings.HasPrefix(src, "/") {
			jsURL = c.siteURL + src
		}
		req, err := http.NewRequest(http.MethodGet, jsURL, nil)
		if err != nil {
			continue
		}
		req.Header.Set("User-Agent", "Mozilla/5.0")
		resp, err := c.httpClient.Do(req)
		if err != nil {
			continue
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		resp.Body.Close()
		if readErr != nil {
			continue
		}
		js := string(body)
		idx := strings.Index(js, "screen-payload")
		if idx < 0 {
			continue
		}
		start := idx - 1200
		if start < 0 {
			start = 0
		}
		candidates := payloadKeyRe.FindAllStringSubmatch(js[start:idx], -1)
		if len(candidates) > 0 {
			return candidates[len(candidates)-1][1]
		}
	}
	return ""
}

func extractPageName(page string) string {
	if m := ogTitleRe.FindStringSubmatch(page); len(m) == 2 {
		return html.UnescapeString(strings.TrimSpace(m[1]))
	}
	if m := titleRe.FindStringSubmatch(page); len(m) == 2 {
		title := html.UnescapeString(strings.TrimSpace(m[1]))
		if i := strings.Index(title, " | "); i >= 0 {
			title = title[:i]
		}
		return strings.TrimSpace(title)
	}
	return ""
}

func officialToMawaqitResponse(resp *officialPrayerTimes) (*MawaqitResponse, error) {
	name := resp.Name
	if name == "" {
		name = resp.Label
	}
	return buildMawaqitResponse(name, resp.Calendar, resp.Jumua, resp.Jumua2, resp.Jumua3)
}

func buildMawaqitResponse(name string, calendar []map[string][]string, jumua, jumua2, jumua3 *string) (*MawaqitResponse, error) {
	if len(calendar) == 0 {
		return nil, fmt.Errorf("empty prayer calendar")
	}
	rawCalendar := make([]map[string]json.RawMessage, len(calendar))
	for i, month := range calendar {
		rawMonth := make(map[string]json.RawMessage, len(month))
		for day, times := range month {
			b, err := json.Marshal(times)
			if err != nil {
				return nil, fmt.Errorf("marshal calendar month %d day %s: %w", i, day, err)
			}
			rawMonth[day] = json.RawMessage(b)
		}
		rawCalendar[i] = rawMonth
	}

	data := &MawaqitResponse{}
	data.RawData.Name = name
	data.RawData.Calendar = rawCalendar
	if jumua != nil {
		data.RawData.Jumua = *jumua
	}
	data.RawData.Jumua2 = jumua2
	data.RawData.Jumua3 = jumua3
	return data, nil
}

// SearchMosques queries the official Mawaqit search API and returns a list of
// {slug, label, localisation}. It requires a Mawaqit API token (or credentials).
func (c *MawaqitClient) SearchMosques(keyword string) ([]MosqueSearchResult, error) {
	q := url.Values{}
	q.Set("word", keyword)
	q.Set("itemsPerPage", "10")

	var raw []struct {
		Slug         *string `json:"slug"`
		Label        string  `json:"label"`
		Name         string  `json:"name"`
		Localisation string  `json:"localisation"`
	}
	if err := c.apiGet("/2.0/mosque/search", q, &raw); err != nil {
		return nil, fmt.Errorf("search mosques: %w", err)
	}

	results := make([]MosqueSearchResult, 0, len(raw))
	for _, r := range raw {
		slug := ""
		if r.Slug != nil {
			slug = *r.Slug
		}
		if slug == "" {
			continue
		}
		label := r.Label
		if label == "" {
			label = r.Name
		}
		results = append(results, MosqueSearchResult{
			Slug:         slug,
			Label:        label,
			Localisation: r.Localisation,
		})
	}
	return results, nil
}
