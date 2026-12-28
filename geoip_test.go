package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/oschwald/geoip2-golang/v2"
)

var allKeys = []string{
	"ip", "country_code", "country_name", "continent", "region_code", "region_name",
	"city", "zip_code", "time_zone", "latitude", "longitude", "metro_code",
}

func TestToResponseEmptyRecordHasAllKeysAsNull(t *testing.T) {
	body, err := json.Marshal(toResponse("10.0.0.1", &geoip2.City{}))
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != len(allKeys) {
		t.Fatalf("got %d keys, want %d: %s", len(got), len(allKeys), body)
	}
	for _, k := range allKeys {
		v, ok := got[k]
		if !ok {
			t.Errorf("missing key %q", k)
			continue
		}
		if k == "ip" {
			if v != "10.0.0.1" {
				t.Errorf("ip = %v", v)
			}
		} else if v != nil {
			t.Errorf("%s = %v, want null", k, v)
		}
	}
}

func TestToResponsePopulated(t *testing.T) {
	lat, lon := 38.7, -9.1
	geo := &geoip2.City{}
	geo.Country.ISOCode = "PT"
	geo.Country.Names.English = "Portugal"
	geo.Continent.Names.English = "Europe"
	geo.City.Names.English = "Lisbon"
	geo.Subdivisions = []geoip2.CitySubdivision{{ISOCode: "11", Names: geoip2.Names{English: "Lisbon"}}}
	geo.Location.Latitude = &lat
	geo.Location.Longitude = &lon
	geo.Location.TimeZone = "Europe/Lisbon"

	r := toResponse("1.2.3.4", geo)
	if *r.CountryCode != "PT" || *r.StateCode != "11" || *r.CityName != "Lisbon" || *r.Latitude != lat {
		t.Fatalf("unexpected response: %+v", r)
	}
	if r.PostalCode != nil || r.MetroCode != nil {
		t.Fatalf("missing values should be nil: %+v", r)
	}
}

func TestClientIP(t *testing.T) {
	tests := []struct {
		name     string
		ipHeader string
		headers  map[string]string
		remote   string
		want     string
	}{
		{"default uses first XFF entry", "", map[string]string{"X-Forwarded-For": "203.0.113.7, 10.0.0.1, 10.0.0.2"}, "10.0.0.3:1234", "203.0.113.7"},
		{"default ignores X-Real-IP", "", map[string]string{"X-Real-IP": "198.51.100.1"}, "192.0.2.5:1234", "192.0.2.5"},
		{"no header falls back to peer", "", nil, "192.0.2.5:1234", "192.0.2.5"},
		{"ipv6 peer", "", nil, "[2001:db8::1]:443", "2001:db8::1"},
		{"invalid header falls back to peer", "", map[string]string{"X-Forwarded-For": "garbage"}, "192.0.2.5:1234", "192.0.2.5"},
		{"custom header", "Fly-Client-IP", map[string]string{"Fly-Client-IP": "203.0.113.9", "X-Forwarded-For": "1.1.1.1"}, "10.0.0.3:1234", "203.0.113.9"},
		{"custom header list", "CF-Connecting-IP", map[string]string{"Cf-Connecting-Ip": " 2001:db8::5 , 10.0.0.1"}, "10.0.0.3:1234", "2001:db8::5"},
		{"custom header missing ignores XFF", "Fly-Client-IP", map[string]string{"X-Forwarded-For": "1.1.1.1"}, "10.0.0.3:1234", "10.0.0.3"},
		{"ipv4-mapped ipv6 is unmapped", "", map[string]string{"X-Forwarded-For": "::ffff:203.0.113.7"}, "10.0.0.3:1234", "203.0.113.7"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &server{ipHeader: tt.ipHeader}
			r := httptest.NewRequest(http.MethodGet, "/geoip", nil)
			r.RemoteAddr = tt.remote
			for k, v := range tt.headers {
				r.Header.Set(k, v)
			}
			if got := s.clientIP(r); got != tt.want {
				t.Errorf("clientIP = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestCORS(t *testing.T) {
	s := &server{allowedOrigins: []string{"https://a.example"}}
	h := s.withHeaders(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))

	for origin, want := range map[string]string{"https://a.example": "https://a.example", "https://b.example": "", "": ""} {
		r := httptest.NewRequest(http.MethodGet, "/geoip", nil)
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if got := w.Header().Get("Access-Control-Allow-Origin"); got != want {
			t.Errorf("origin %q: ACAO = %q, want %q", origin, got, want)
		}
	}
}

func TestInvalidIPReturns400(t *testing.T) {
	s := &server{}
	w := httptest.NewRecorder()
	s.routes("/geoip").ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/geoip/not-an-ip", nil))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d", w.Code)
	}
	if w.Body.String() != `{"error":"Invalid IP address"}` {
		t.Fatalf("body = %s", w.Body.String())
	}
}
