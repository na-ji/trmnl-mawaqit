package main

import (
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"net/http"
	"strings"

	"github.com/rs/zerolog/log"
)

type Handlers struct {
	store        *Store
	mawaqit      *MawaqitClient
	tmpl         *template.Template
	markupCache  *MarkupCache
	clientID     string
	clientSecret string
}

// Install GET /install
// TRMNL redirects users here with code + installation_callback_url
func (h *Handlers) Install(w http.ResponseWriter, r *http.Request) {
	code := r.URL.Query().Get("code")
	callbackURL := r.URL.Query().Get("installation_callback_url")

	if code == "" || callbackURL == "" {
		http.Error(w, "missing code or installation_callback_url", http.StatusBadRequest)
		return
	}

	// Exchange code for access token
	body := fmt.Sprintf(
		`{"code":%q,"client_id":%q,"client_secret":%q,"grant_type":"authorization_code"}`,
		code, h.clientID, h.clientSecret,
	)

	resp, err := http.Post(
		"https://usetrmnl.com/oauth/token",
		"application/json",
		strings.NewReader(body),
	)
	if err != nil {
		log.Error().Err(err).Msg("oauth token exchange failed")
		http.Error(w, "token exchange failed", http.StatusInternalServerError)
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(resp.Body)
		log.Error().Int("status", resp.StatusCode).Str("body", string(respBody)).Msg("oauth token exchange failed")
		http.Error(w, "token exchange failed", http.StatusInternalServerError)
		return
	}

	// We don't need to store the token here — it arrives again in the success webhook.
	http.Redirect(w, r, callbackURL, http.StatusFound)
}

// InstallCallback POST /install/callback
// TRMNL sends this webhook after successful installation
func (h *Handlers) InstallCallback(w http.ResponseWriter, r *http.Request) {
	accessToken := extractBearerToken(r)
	if accessToken == "" {
		http.Error(w, "missing authorization", http.StatusUnauthorized)
		return
	}

	var payload struct {
		User struct {
			UUID            string `json:"uuid"`
			Name            string `json:"name"`
			TimeZoneIANA    string `json:"time_zone_iana"`
			PluginSettingID int64  `json:"plugin_setting_id"`
		} `json:"user"`
	}
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}

	if payload.User.UUID == "" {
		http.Error(w, "missing user uuid", http.StatusBadRequest)
		return
	}

	user := User{
		UUID:            payload.User.UUID,
		AccessToken:     accessToken,
		MosqueSlug:      "",
		Timezone:        payload.User.TimeZoneIANA,
		PluginSettingID: payload.User.PluginSettingID,
	}

	if err := h.store.SaveUser(user); err != nil {
		log.Error().Err(err).Str("uuid", user.UUID).Msg("save user failed")
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	if count, err := h.store.CountUsers(); err == nil {
		registeredUsers.Set(float64(count))
	} else {
		log.Warn().Err(err).Msg("count users failed")
	}
	log.Info().Str("uuid", user.UUID).Str("timezone", user.Timezone).Msg("user installed")
	w.WriteHeader(http.StatusOK)
}

// Manage GET /manage
// TRMNL opens this in an iframe/webview for the user to configure settings
func (h *Handlers) Manage(w http.ResponseWriter, r *http.Request) {
	uuid := r.URL.Query().Get("uuid")
	if uuid == "" {
		http.Error(w, "missing uuid", http.StatusBadRequest)
		return
	}

	user, err := h.store.GetUser(uuid)
	if err != nil {
		log.Error().Err(err).Str("uuid", uuid).Msg("get user failed")
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	lang := detectLang(r)
	data := struct {
		UUID            string
		MosqueSlug      string
		Message         string
		Lang            string
		T               Translations
		PluginSettingID int64
	}{
		UUID:       uuid,
		MosqueSlug: "",
		Lang:       lang,
		T:          T(lang),
	}
	if user != nil {
		data.MosqueSlug = user.MosqueSlug
		data.PluginSettingID = user.PluginSettingID
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := h.tmpl.ExecuteTemplate(w, "manage.html", data); err != nil {
		log.Error().Err(err).Str("uuid", uuid).Msg("render manage template")
	}
}

// ManageSearch GET /manage/search?q=...
// Returns a JSON list of mosques matching the keyword. Used by the manage
// page's autocomplete. The client is responsible for debouncing.
func (h *Handlers) ManageSearch(w http.ResponseWriter, r *http.Request) {
	keyword := strings.TrimSpace(r.URL.Query().Get("q"))
	if len(keyword) < 2 {
		writeJSON(w, []MosqueSearchResult{})
		return
	}

	results, err := h.mawaqit.SearchMosques(keyword)
	if err != nil {
		log.Error().Err(err).Str("q", keyword).Msg("mosque search failed")
		http.Error(w, "search failed", http.StatusBadGateway)
		return
	}
	writeJSON(w, results)
}

// ManageSave POST /manage
// Form submission from the manage page
func (h *Handlers) ManageSave(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form data", http.StatusBadRequest)
		return
	}

	uuid := r.FormValue("uuid")
	mosqueSlug := strings.TrimSpace(r.FormValue("mosque_slug"))

	if uuid == "" {
		http.Error(w, "missing uuid", http.StatusBadRequest)
		return
	}
	if mosqueSlug == "" {
		http.Error(w, "mosque slug is required", http.StatusBadRequest)
		return
	}

	// Validate the slug by fetching from Mawaqit API
	_, err := h.mawaqit.GetMosqueData(mosqueSlug, "UTC")
	if err != nil {
		log.Error().Err(err).Str("uuid", uuid).Str("slug", mosqueSlug).Msg("mawaqit validation failed")
	}

	if err := h.store.UpdateMosqueSlug(uuid, mosqueSlug); err != nil {
		log.Error().Err(err).Str("uuid", uuid).Msg("update mosque slug failed")
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	lang := r.FormValue("lang")
	if lang != "fr" && lang != "en" {
		lang = "en"
	}

	var pluginSettingID int64
	if user, err := h.store.GetUser(uuid); err == nil && user != nil {
		pluginSettingID = user.PluginSettingID
	}

	data := struct {
		UUID            string
		MosqueSlug      string
		Message         string
		Lang            string
		T               Translations
		PluginSettingID int64
	}{
		UUID:            uuid,
		MosqueSlug:      mosqueSlug,
		Message:         T(lang)["SuccessMsg"],
		Lang:            lang,
		T:               T(lang),
		PluginSettingID: pluginSettingID,
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := h.tmpl.ExecuteTemplate(w, "manage.html", data); err != nil {
		log.Error().Err(err).Str("uuid", uuid).Msg("render manage template")
	}
}

// Markup POST /markup
// TRMNL calls this to get rendered HTML for the device
func (h *Handlers) Markup(w http.ResponseWriter, r *http.Request) {
	accessToken := extractBearerToken(r)
	if accessToken == "" {
		http.Error(w, "missing authorization", http.StatusUnauthorized)
		return
	}

	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form data", http.StatusBadRequest)
		return
	}

	userUUID := r.FormValue("user_uuid")
	if userUUID == "" {
		http.Error(w, "missing user_uuid", http.StatusBadRequest)
		return
	}

	user, err := h.store.GetUser(userUUID)
	if err != nil {
		log.Error().Err(err).Str("uuid", userUUID).Msg("get user failed")
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if user == nil {
		http.Error(w, "user not found", http.StatusNotFound)
		return
	}

	if user.MosqueSlug == "" {
		msg := `<div style="display:flex;align-items:center;justify-content:center;width:800px;height:480px;font-family:sans-serif;font-size:32px;text-align:center;padding:40px;box-sizing:border-box;">Please configure your mosque in the plugin settings.</div>`
		writeJSON(w, MarkupResult{
			Markup:          msg,
			MarkupHalfHoriz: msg,
			MarkupHalfVert:  msg,
			MarkupQuadrant:  msg,
		})
		return
	}

	markupRequestsTotal.WithLabelValues(user.MosqueSlug).Inc()

	// Check markup cache first (per-mosque, expires at next prayer time)
	if cached := h.markupCache.Get(user.MosqueSlug); cached != nil {
		markupCacheHitsTotal.WithLabelValues(user.MosqueSlug).Inc()
		writeJSON(w, cached)
		return
	}

	tz := user.Timezone
	if tz == "" {
		tz = "UTC"
	}

	data, err := h.mawaqit.GetMosqueData(user.MosqueSlug, tz)
	if err != nil {
		log.Error().Err(err).Str("uuid", userUUID).Str("slug", user.MosqueSlug).Msg("fetch mawaqit data")
		http.Error(w, "failed to fetch prayer times", http.StatusBadGateway)
		return
	}

	pd, err := buildPrayerDisplay(data, tz)
	if err != nil {
		log.Error().Err(err).Str("uuid", userUUID).Msg("build prayer display")
		http.Error(w, "failed to compute prayer times", http.StatusInternalServerError)
		return
	}

	result, err := renderAllMarkup(h.tmpl, pd)
	if err != nil {
		log.Error().Err(err).Str("uuid", userUUID).Msg("render markup")
		http.Error(w, "failed to render markup", http.StatusInternalServerError)
		return
	}

	// Cache the rendered markup until the next prayer time
	h.markupCache.Set(user.MosqueSlug, result, pd.NextPrayerTime)

	writeJSON(w, result)
}

// Uninstall POST /uninstall
// TRMNL sends this when the user uninstalls the plugin
func (h *Handlers) Uninstall(w http.ResponseWriter, r *http.Request) {
	accessToken := extractBearerToken(r)
	if accessToken == "" {
		http.Error(w, "missing authorization", http.StatusUnauthorized)
		return
	}

	var payload struct {
		UserUUID string `json:"user_uuid"`
	}
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}

	if payload.UserUUID == "" {
		http.Error(w, "missing user_uuid", http.StatusBadRequest)
		return
	}

	if err := h.store.DeleteUser(payload.UserUUID); err != nil {
		log.Error().Err(err).Str("uuid", payload.UserUUID).Msg("delete user failed")
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	if count, err := h.store.CountUsers(); err == nil {
		registeredUsers.Set(float64(count))
	} else {
		log.Warn().Err(err).Msg("count users failed")
	}
	log.Info().Str("uuid", payload.UserUUID).Msg("user uninstalled")
	w.WriteHeader(http.StatusOK)
}

func extractBearerToken(r *http.Request) string {
	auth := r.Header.Get("Authorization")
	if !strings.HasPrefix(auth, "Bearer ") {
		return ""
	}
	return strings.TrimPrefix(auth, "Bearer ")
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(v); err != nil {
		log.Error().Err(err).Msg("write json response")
	}
}
