package glance

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// weatherLocationsFileName is created next to the main config file. It holds
// the locations that were picked in the browser, so they survive restarts.
const weatherLocationsFileName = "weather-locations.json"

// weatherLocationStore keeps location overrides for weather widgets that have
// `allow-location-change: true`. An override is keyed by the widget's
// configured `location` value, so all widgets that share one configured
// location (for example the same ${WEATHER_LOCATION} on two pages) follow it.
type weatherLocationStore struct {
	mu          sync.Mutex
	path        string
	overrides   map[string]openMeteoPlaceResponseJson
	versions    map[string]uint64
	allowedKeys map[string]struct{}
}

func newWeatherLocationStore(path string) *weatherLocationStore {
	store := &weatherLocationStore{
		path:        path,
		overrides:   make(map[string]openMeteoPlaceResponseJson),
		versions:    make(map[string]uint64),
		allowedKeys: make(map[string]struct{}),
	}

	if path == "" {
		return store
	}

	contents, err := os.ReadFile(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			log.Printf("Could not read %s: %v", path, err)
		}
		return store
	}

	if err := json.Unmarshal(contents, &store.overrides); err != nil {
		log.Printf("Could not parse %s, ignoring saved weather locations: %v", path, err)
		store.overrides = make(map[string]openMeteoPlaceResponseJson)
		return store
	}

	for key := range store.overrides {
		store.versions[key] = 1
	}

	return store
}

func (s *weatherLocationStore) allow(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.allowedKeys[key] = struct{}{}
}

func (s *weatherLocationStore) isAllowed(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.allowedKeys[key]
	return ok
}

func (s *weatherLocationStore) version(key string) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.versions[key]
}

// get returns a copy of the override for key, or nil when there is none.
func (s *weatherLocationStore) get(key string) (*openMeteoPlaceResponseJson, uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()

	place, ok := s.overrides[key]
	if !ok {
		return nil, s.versions[key]
	}

	return &place, s.versions[key]
}

func (s *weatherLocationStore) set(key string, place *openMeteoPlaceResponseJson) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if place == nil {
		delete(s.overrides, key)
	} else {
		s.overrides[key] = *place
	}
	s.versions[key]++

	return s.saveLocked()
}

func (s *weatherLocationStore) saveLocked() error {
	if s.path == "" {
		return nil
	}

	contents, err := json.MarshalIndent(s.overrides, "", "  ")
	if err != nil {
		return err
	}

	// Write to a temporary file first, so a crash never leaves half a file.
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, contents, 0o644); err != nil {
		return err
	}

	return os.Rename(tmp, s.path)
}

func weatherLocationsPathFromConfigPath(configPath string) string {
	if configPath == "" {
		return ""
	}

	return filepath.Join(filepath.Dir(configPath), weatherLocationsFileName)
}

type weatherLocationRequest struct {
	Key       string   `json:"key"`
	Name      string   `json:"name"`
	Latitude  *float64 `json:"latitude"`
	Longitude *float64 `json:"longitude"`
	Reset     bool     `json:"reset"`
}

// handleWeatherLocationRequest sets, or resets, the location of the weather
// widgets that share a configured location. The widgets pick up the change on
// their next update check, and the SSE loop pushes the new HTML to open tabs.
func (a *application) handleWeatherLocationRequest(w http.ResponseWriter, r *http.Request) {
	if a.handleUnauthorizedResponse(w, r, showUnauthorizedJSON) {
		return
	}

	// A JSON content type cannot be sent cross-site without a CORS preflight,
	// which glance does not answer. This blocks form-based CSRF.
	if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		http.Error(w, "content type must be application/json", http.StatusUnsupportedMediaType)
		return
	}

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4*1024))
	if err != nil {
		http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
		return
	}

	var req weatherLocationRequest
	if err := json.Unmarshal(body, &req); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}

	if !a.weatherLocations.isAllowed(req.Key) {
		http.Error(w, "no weather widget with this location allows changes", http.StatusNotFound)
		return
	}

	var place *openMeteoPlaceResponseJson

	switch {
	case req.Reset:
		place = nil
	case req.Latitude != nil && req.Longitude != nil:
		place, err = fetchOpenMeteoPlaceFromCoordinates(*req.Latitude, *req.Longitude)
	case strings.TrimSpace(req.Name) != "":
		name := strings.TrimSpace(req.Name)
		if len(name) > 200 {
			http.Error(w, "location name too long", http.StatusBadRequest)
			return
		}
		place, err = fetchOpenMeteoPlaceFromName(name)
	default:
		http.Error(w, "give a name, coordinates or reset", http.StatusBadRequest)
		return
	}

	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnprocessableEntity)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}

	if err := a.weatherLocations.set(req.Key, place); err != nil {
		log.Printf("Could not save weather location: %v", err)
		http.Error(w, "could not save location", http.StatusInternalServerError)
		return
	}

	response := map[string]any{"ok": true, "reset": place == nil}
	if place != nil {
		response["name"] = place.Name
		response["area"] = place.Area
		response["country"] = place.Country
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(response)
}

type nominatimReverseResponseJson struct {
	Address struct {
		City         string `json:"city"`
		Town         string `json:"town"`
		Village      string `json:"village"`
		Municipality string `json:"municipality"`
		Suburb       string `json:"suburb"`
		County       string `json:"county"`
		State        string `json:"state"`
		Country      string `json:"country"`
	} `json:"address"`
}

type openMeteoTimezoneResponseJson struct {
	Timezone string `json:"timezone"`
}

// fetchOpenMeteoPlaceFromCoordinates builds a place from browser coordinates.
// The coordinates are rounded to 2 decimals (about 1 km) before they leave the
// server. Open-Meteo gives the timezone, OpenStreetMap Nominatim the name,
// because Open-Meteo has no reverse geocoding.
func fetchOpenMeteoPlaceFromCoordinates(latitude, longitude float64) (*openMeteoPlaceResponseJson, error) {
	if math.IsNaN(latitude) || math.IsNaN(longitude) || latitude < -90 || latitude > 90 || longitude < -180 || longitude > 180 {
		return nil, errors.New("coordinates out of range")
	}

	latitude = math.Round(latitude*100) / 100
	longitude = math.Round(longitude*100) / 100

	tzQuery := url.Values{}
	tzQuery.Set("latitude", fmt.Sprintf("%.2f", latitude))
	tzQuery.Set("longitude", fmt.Sprintf("%.2f", longitude))
	tzQuery.Set("timezone", "auto")
	tzQuery.Set("forecast_days", "1")
	tzRequest, _ := http.NewRequest("GET", "https://api.open-meteo.com/v1/forecast?"+tzQuery.Encode(), nil)
	tzResponse, err := decodeJsonFromRequest[openMeteoTimezoneResponseJson](defaultHTTPClient, tzRequest)
	if err != nil {
		return nil, fmt.Errorf("fetching timezone: %v", err)
	}

	loc, err := time.LoadLocation(tzResponse.Timezone)
	if err != nil {
		return nil, fmt.Errorf("loading timezone %q: %v", tzResponse.Timezone, err)
	}

	place := &openMeteoPlaceResponseJson{
		Name:      fmt.Sprintf("%.2f, %.2f", latitude, longitude),
		Latitude:  latitude,
		Longitude: longitude,
		Timezone:  tzResponse.Timezone,
		location:  loc,
	}

	nameQuery := url.Values{}
	nameQuery.Set("lat", fmt.Sprintf("%.2f", latitude))
	nameQuery.Set("lon", fmt.Sprintf("%.2f", longitude))
	nameQuery.Set("format", "jsonv2")
	nameQuery.Set("zoom", "10")
	nameQuery.Set("accept-language", "en")
	nameRequest, _ := http.NewRequest("GET", "https://nominatim.openstreetmap.org/reverse?"+nameQuery.Encode(), nil)
	// Nominatim's usage policy asks for a User-Agent that names the application.
	nameRequest.Header.Set("User-Agent", "glance-reloaded weather widget")

	nameResponse, err := decodeJsonFromRequest[nominatimReverseResponseJson](defaultHTTPClient, nameRequest)
	if err != nil {
		// The weather still works without a name, so keep the coordinates.
		log.Printf("Reverse geocoding failed, showing coordinates instead: %v", err)
		return place, nil
	}

	address := nameResponse.Address
	for _, candidate := range []string{address.City, address.Town, address.Village, address.Municipality, address.Suburb, address.County} {
		if candidate != "" {
			place.Name = candidate
			break
		}
	}
	place.Area = address.State
	place.Country = address.Country

	return place, nil
}
