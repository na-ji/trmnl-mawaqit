package main

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

func testCalendar(yearTimes []string) []map[string][]string {
	month := make(map[string][]string, 31)
	for d := 1; d <= 31; d++ {
		month[fmt.Sprintf("%d", d)] = yearTimes
	}
	cal := make([]map[string][]string, 12)
	for i := range cal {
		cal[i] = month
	}
	return cal
}

func TestGetDayTimesImsak(t *testing.T) {
	data := &MawaqitResponse{}
	data.RawData.Calendar = make([]map[string]json.RawMessage, 12)
	times := []string{"05:00", "05:20", "06:40", "12:30", "15:45", "18:00", "19:30"}
	b, _ := json.Marshal(times)
	month := map[string]json.RawMessage{"1": json.RawMessage(b)}
	data.RawData.Calendar[0] = month

	got, err := data.GetDayTimes(0, 1)
	if err != nil {
		t.Fatalf("GetDayTimes: %v", err)
	}
	if len(got) != 6 {
		t.Fatalf("len = %d, want 6", len(got))
	}
	if got[0] != "05:20" || got[5] != "19:30" {
		t.Errorf("unexpected times after dropping Imsak: %v", got)
	}
}

func TestOfficialAPIGetMosqueData(t *testing.T) {
	const uuid = "05b4d393-fb76-4d9b-b2a4-f98ab4c4b64f"
	cal := testCalendar([]string{"06:00", "07:30", "12:30", "15:45", "18:00", "19:30"})

	mux := http.NewServeMux()
	mux.HandleFunc("GET /fr/test-mosque", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `<html><head><meta property="og:title" content="Test Mosque"></head><body><div data-remote="/api/2.0/mosque/%s/weather"></div></body></html>`, uuid)
	})
	mux.HandleFunc("GET /2.0/mosque/"+uuid+"/prayer-times", func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Api-Access-Token"); got != "secret-token" {
			t.Errorf("Api-Access-Token = %q", got)
		}
		json.NewEncoder(w).Encode(map[string]any{
			"uuid":     uuid,
			"name":     "Test Mosque API",
			"timezone": "Europe/Paris",
			"calendar": cal,
			"jumua":    "12:45",
			"jumua2":   "13:30",
		})
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := NewMawaqitClient(srv.URL, "secret-token", "", "")
	c.siteURL = srv.URL

	data, err := c.GetMosqueData("test-mosque", "UTC")
	if err != nil {
		t.Fatalf("GetMosqueData: %v", err)
	}
	if data.RawData.Name != "Test Mosque API" {
		t.Errorf("Name = %q", data.RawData.Name)
	}
	if data.RawData.Jumua != "12:45" {
		t.Errorf("Jumua = %q", data.RawData.Jumua)
	}
	if data.RawData.Jumua2 == nil || *data.RawData.Jumua2 != "13:30" {
		t.Errorf("Jumua2 = %v", data.RawData.Jumua2)
	}
	got, err := data.GetDayTimes(0, 1)
	if err != nil {
		t.Fatalf("GetDayTimes: %v", err)
	}
	if got[0] != "06:00" || got[5] != "19:30" {
		t.Errorf("times = %v", got)
	}
}

func TestOfficialAPILogin(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /2.0/me", func(w http.ResponseWriter, r *http.Request) {
		u, p, ok := r.BasicAuth()
		if !ok || u != "user@example.com" || p != "pass" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"id": 1, "apiAccessToken": "login-token"})
	})
	mux.HandleFunc("GET /2.0/mosque/search", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Api-Access-Token") != "login-token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		json.NewEncoder(w).Encode([]map[string]any{
			{"slug": "mosque-1", "label": "Mosque 1", "localisation": "Paris"},
		})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := NewMawaqitClient(srv.URL, "", "user@example.com", "pass")
	results, err := c.SearchMosques("mosque")
	if err != nil {
		t.Fatalf("SearchMosques: %v", err)
	}
	if len(results) != 1 || results[0].Slug != "mosque-1" || results[0].Label != "Mosque 1" {
		t.Errorf("results = %+v", results)
	}
}

func TestPageFallbackDecode(t *testing.T) {
	cal := testCalendar([]string{"06:00", "07:30", "12:30", "15:45", "18:00", "19:30"})
	payload := map[string]any{
		"calendar": cal,
		"jumua":    "12:45",
		"jumua2":   "13:30",
		"jumua3":   nil,
	}
	plain, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	iv := []byte("0123456789abcdef")
	key := []byte(defaultPayloadKey)
	body := make([]byte, len(plain))
	for i := range plain {
		body[i] = plain[i] ^ iv[i%16] ^ key[i%32]
	}
	encoded := base64.StdEncoding.EncodeToString(append(iv, body...))

	mux := http.NewServeMux()
	mux.HandleFunc("GET /fr/test-mosque", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `<html><head><meta property="og:title" content="Page Mosque"></head><body><script type="application/octet-stream" id="screen-payload">%s</script></body></html>`, encoded)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := NewMawaqitClient(srv.URL, "", "", "")
	c.siteURL = srv.URL

	data, err := c.GetMosqueData("test-mosque", "UTC")
	if err != nil {
		t.Fatalf("GetMosqueData fallback: %v", err)
	}
	if data.RawData.Name != "Page Mosque" {
		t.Errorf("Name = %q", data.RawData.Name)
	}
	if data.RawData.Jumua != "12:45" {
		t.Errorf("Jumua = %q", data.RawData.Jumua)
	}
	if strings.TrimSpace(data.RawData.Jumua) == "" {
		t.Error("empty Jumua")
	}
}

func TestStaleCacheServedWhenAPIUnavailable(t *testing.T) {
	const uuid = "05b4d393-fb76-4d9b-b2a4-f98ab4c4b64f"
	var fail bool
	cal := testCalendar([]string{"06:00", "07:30", "12:30", "15:45", "18:00", "19:30"})

	mux := http.NewServeMux()
	mux.HandleFunc("GET /fr/test-mosque", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `<html><head><meta property="og:title" content="Test Mosque"></head><body><div data-remote="/api/2.0/mosque/%s/weather"></div></body></html>`, uuid)
	})
	mux.HandleFunc("GET /2.0/mosque/"+uuid+"/prayer-times", func(w http.ResponseWriter, r *http.Request) {
		if fail {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{
			"uuid":     uuid,
			"name":     "Test Mosque API",
			"timezone": "UTC",
			"calendar": cal,
			"jumua":    "12:45",
		})
	})
	mux.HandleFunc("GET /fr/test-mosque-fallback", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "down", http.StatusServiceUnavailable)
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	now := time.Date(2025, 1, 1, 10, 0, 0, 0, time.UTC)
	c := NewMawaqitClient(srv.URL, "secret-token", "", "")
	c.siteURL = srv.URL
	c.nowFunc = func() time.Time { return now }

	data, err := c.GetMosqueData("test-mosque", "UTC")
	if err != nil {
		t.Fatalf("initial GetMosqueData: %v", err)
	}
	if data.RawData.Name != "Test Mosque API" {
		t.Fatalf("Name = %q", data.RawData.Name)
	}

	// Expired the next day, but within the 7 following days, and the API is down:
	// stale data must be served.
	fail = true
	now = time.Date(2025, 1, 3, 12, 0, 0, 0, time.UTC)
	data, err = c.GetMosqueData("test-mosque", "UTC")
	if err != nil {
		t.Fatalf("GetMosqueData with API down within retention: %v", err)
	}
	if data.RawData.Name != "Test Mosque API" {
		t.Fatalf("stale data Name = %q", data.RawData.Name)
	}

	// Last second before stale retention ends (Jan 2 00:00 + 7 days = Jan 9 00:00).
	now = time.Date(2025, 1, 8, 23, 59, 59, 0, time.UTC)
	if _, err = c.GetMosqueData("test-mosque", "UTC"); err != nil {
		t.Fatalf("GetMosqueData at end of retention: %v", err)
	}

	// Beyond retention: the failure must be returned.
	now = time.Date(2025, 1, 9, 0, 0, 1, 0, time.UTC)
	if _, err = c.GetMosqueData("test-mosque", "UTC"); err == nil {
		t.Fatal("expected error once stale retention has passed")
	}
}

func gaugeValue(t *testing.T, name string) float64 {
	t.Helper()
	mfs, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}
	for _, mf := range mfs {
		if mf.GetName() == name && len(mf.GetMetric()) > 0 {
			return mf.GetMetric()[0].GetGauge().GetValue()
		}
	}
	t.Fatalf("gauge %q not found", name)
	return 0
}

func TestMawaqitAPIUpGauge(t *testing.T) {
	const uuid = "05b4d393-fb76-4d9b-b2a4-f98ab4c4b64f"
	fail := false
	mux := http.NewServeMux()
	mux.HandleFunc("GET /fr/test-mosque", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `<html><body><div data-remote="/api/2.0/mosque/%s/weather"></div></body></html>`, uuid)
	})
	mux.HandleFunc("GET /2.0/mosque/"+uuid+"/prayer-times", func(w http.ResponseWriter, r *http.Request) {
		if fail {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{
			"uuid": uuid, "name": "Test Mosque", "timezone": "UTC",
			"calendar": testCalendar([]string{"06:00", "07:30", "12:30", "15:45", "18:00", "19:30"}),
		})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := NewMawaqitClient(srv.URL, "secret-token", "", "")
	c.siteURL = srv.URL
	if _, err := c.GetMosqueData("test-mosque", "UTC"); err != nil {
		t.Fatalf("GetMosqueData: %v", err)
	}
	if got := gaugeValue(t, "trmnl_mawaqit_api_up"); got != 1 {
		t.Fatalf("mawaqit_api_up = %v, want 1", got)
	}

	// Force a fresh fetch against a failing official API.
	fail = true
	c.mu.Lock()
	delete(c.cache, "test-mosque")
	c.mu.Unlock()
	if _, err := c.GetMosqueData("test-mosque", "UTC"); err == nil {
		t.Fatal("expected error when official API and page fallback fail")
	}
	if got := gaugeValue(t, "trmnl_mawaqit_api_up"); got != 0 {
		t.Fatalf("mawaqit_api_up = %v, want 0", got)
	}
}
