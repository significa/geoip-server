package main

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/oschwald/geoip2-golang/v2"
)

const updateURLTemplate = "https://updates.maxmind.com/geoip/databases/%s/update"

// version is set at build time from the APP_VERSION build arg.
var version = "dev"

// geoResponse is the public API shape. Every key is always present; values
// the database does not have are null.
type geoResponse struct {
	IP          string   `json:"ip"`
	CountryCode *string  `json:"country_code"`
	CountryName *string  `json:"country_name"`
	Continent   *string  `json:"continent"`
	StateCode   *string  `json:"region_code"`
	StateName   *string  `json:"region_name"`
	CityName    *string  `json:"city"`
	PostalCode  *string  `json:"zip_code"`
	TimeZone    *string  `json:"time_zone"`
	Latitude    *float64 `json:"latitude"`
	Longitude   *float64 `json:"longitude"`
	MetroCode   *uint    `json:"metro_code"`
}

type config struct {
	bindIP         string
	port           string
	prefix         string
	license        string
	accountID      string
	edition        string
	updateInterval time.Duration
	allowedOrigins []string
	ipHeader       string
}

type server struct {
	db             atomic.Pointer[geoip2.Reader]
	allowedOrigins []string
	ipHeader       string
}

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))
	slog.Info("starting", "version", version)

	cfg, err := loadConfig(os.Args[1:])
	if err != nil {
		slog.Error("invalid configuration", "error", err)
		os.Exit(2)
	}

	s := &server{allowedOrigins: cfg.allowedOrigins, ipHeader: cfg.ipHeader}

	if err := s.update(cfg); err != nil {
		slog.Error("initial database download failed", "error", err)
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	go func() {
		ticker := time.NewTicker(cfg.updateInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := s.update(cfg); err != nil {
					slog.Error("database update failed, keeping current database", "error", err)
				}
			}
		}
	}()

	srv := &http.Server{
		Addr:              net.JoinHostPort(cfg.bindIP, cfg.port),
		Handler:           s.routes(cfg.prefix),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()

	slog.Info("listening", "addr", srv.Addr, "ip_header", headerOrDefault(cfg.ipHeader))
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		slog.Error("server failed", "error", err)
		os.Exit(1)
	}
	if db := s.db.Load(); db != nil {
		_ = db.Close()
	}
	slog.Info("shut down")
}

// loadConfig reads configuration from environment variables; command-line
// flags take precedence.
func loadConfig(args []string) (config, error) {
	var (
		cfg            config
		allowedOrigins string
		updateHours    int
	)

	defaultHours, err := strconv.Atoi(envOr("UPDATE_INTERVAL_HOURS", "24"))
	if err != nil {
		return cfg, fmt.Errorf("UPDATE_INTERVAL_HOURS: %w", err)
	}

	fs := flag.NewFlagSet("geoip", flag.ContinueOnError)
	fs.StringVar(&cfg.license, "license", os.Getenv("MAXMIND_LICENSE"), "MaxMind license key (env MAXMIND_LICENSE)")
	fs.StringVar(&cfg.accountID, "account-id", os.Getenv("MAXMIND_ACCOUNT_ID"), "MaxMind account ID (env MAXMIND_ACCOUNT_ID)")
	fs.StringVar(&cfg.edition, "edition", envOr("MAXMIND_EDITION", "GeoLite2-City"), "database edition to download (env MAXMIND_EDITION)")
	fs.StringVar(&cfg.bindIP, "bindip", envOr("BIND_IP", "0.0.0.0"), "address to bind to (env BIND_IP)")
	fs.StringVar(&cfg.port, "port", envOr("PORT", "8080"), "port to listen on (env PORT)")
	fs.StringVar(&cfg.prefix, "route-prefix", envOr("ROUTE_PREFIX", "/geoip"), "route prefix for the lookup endpoints (env ROUTE_PREFIX)")
	fs.IntVar(&updateHours, "update-interval", defaultHours, "hours between database updates (env UPDATE_INTERVAL_HOURS)")
	fs.StringVar(&allowedOrigins, "allowed-origins", os.Getenv("ALLOWED_ORIGINS"), "comma-separated CORS origins, or * (env ALLOWED_ORIGINS)")
	fs.StringVar(&cfg.ipHeader, "ip-header", os.Getenv("IP_HEADER"), "header holding the client IP, e.g. Fly-Client-IP; default X-Forwarded-For (env IP_HEADER)")
	if err := fs.Parse(args); err != nil {
		return cfg, err
	}

	if cfg.license == "" || cfg.accountID == "" {
		return cfg, errors.New("MAXMIND_LICENSE and MAXMIND_ACCOUNT_ID are required")
	}
	if updateHours < 1 {
		return cfg, errors.New("update interval must be at least 1 hour")
	}
	cfg.prefix = "/" + strings.Trim(cfg.prefix, "/")
	if cfg.prefix == "/" {
		return cfg, errors.New("route prefix must not be empty")
	}
	cfg.updateInterval = time.Duration(updateHours) * time.Hour
	cfg.allowedOrigins = splitList(allowedOrigins)
	cfg.ipHeader = strings.TrimSpace(cfg.ipHeader)
	return cfg, nil
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func splitList(s string) []string {
	var out []string
	for _, part := range strings.Split(s, ",") {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}

func headerOrDefault(h string) string {
	if h == "" {
		return "X-Forwarded-For"
	}
	return h
}

func (s *server) routes(prefix string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	lookup := s.withLogging(s.withHeaders(http.HandlerFunc(s.geoHandler)))
	mux.Handle("GET "+prefix, lookup)
	mux.Handle("GET "+prefix+"/{ip}", lookup)
	return mux
}

// requestInfo lets the handler add fields to the request's log line.
type requestInfo struct {
	lookupIP string
}

type requestInfoKey struct{}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(status int) {
	r.status = status
	r.ResponseWriter.WriteHeader(status)
}

func (s *server) withLogging(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		info := &requestInfo{}
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}

		next.ServeHTTP(rec, r.WithContext(context.WithValue(r.Context(), requestInfoKey{}, info)))

		slog.Info("request",
			"method", r.Method,
			"path", r.URL.Path,
			"status", rec.status,
			"duration_ms", time.Since(start).Milliseconds(),
			"source_ip", s.clientIP(r),
			"remote_addr", r.RemoteAddr,
			"origin", r.Header.Get("Origin"),
			"referer", r.Header.Get("Referer"),
			"user_agent", r.UserAgent(),
			"lookup_ip", info.lookupIP,
		)
	})
}

func (s *server) withHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Add("Vary", "Origin")
		if origin := r.Header.Get("Origin"); originIsAllowed(origin, s.allowedOrigins) {
			w.Header().Set("Access-Control-Allow-Methods", "GET")
			w.Header().Set("Access-Control-Allow-Origin", origin)
		}
		next.ServeHTTP(w, r)
	})
}

func originIsAllowed(origin string, allowedOrigins []string) bool {
	if origin == "" {
		return false
	}
	for _, allowed := range allowedOrigins {
		if allowed == "*" || allowed == origin {
			return true
		}
	}
	return false
}

// clientIP returns the caller's IP. It reads the configured header
// (X-Forwarded-For by default); when the header holds a list, the first
// entry (the one closest to the client) is used. Falls back to the TCP peer
// address when the header is missing or invalid.
func (s *server) clientIP(r *http.Request) string {
	if v := r.Header.Get(headerOrDefault(s.ipHeader)); v != "" {
		first, _, _ := strings.Cut(v, ",")
		if addr, err := netip.ParseAddr(strings.TrimSpace(first)); err == nil {
			return addr.Unmap().String()
		}
	}
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}

func (s *server) geoHandler(w http.ResponseWriter, r *http.Request) {
	ipStr := r.PathValue("ip")
	if ipStr == "" {
		ipStr = s.clientIP(r)
	}
	if info, ok := r.Context().Value(requestInfoKey{}).(*requestInfo); ok {
		info.lookupIP = ipStr
	}

	addr, err := netip.ParseAddr(ipStr)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Invalid IP address"})
		return
	}

	geo, err := s.db.Load().City(addr.Unmap())
	if err != nil {
		slog.Error("lookup failed", "ip", ipStr, "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "Lookup error"})
		return
	}

	writeJSON(w, http.StatusOK, toResponse(ipStr, geo))
}

func toResponse(ip string, geo *geoip2.City) geoResponse {
	resp := geoResponse{
		IP:          ip,
		CountryCode: nonEmpty(geo.Country.ISOCode),
		CountryName: nonEmpty(geo.Country.Names.English),
		Continent:   nonEmpty(geo.Continent.Names.English),
		CityName:    nonEmpty(geo.City.Names.English),
		PostalCode:  nonEmpty(geo.Postal.Code),
		TimeZone:    nonEmpty(geo.Location.TimeZone),
		Latitude:    geo.Location.Latitude,
		Longitude:   geo.Location.Longitude,
	}
	if len(geo.Subdivisions) > 0 {
		resp.StateCode = nonEmpty(geo.Subdivisions[0].ISOCode)
		resp.StateName = nonEmpty(geo.Subdivisions[0].Names.English)
	}
	if mc := geo.Location.MetroCode; mc != 0 {
		resp.MetroCode = &mc
	}
	return resp
}

func nonEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	body, err := json.Marshal(v)
	if err != nil {
		slog.Error("encoding response failed", "error", err)
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

func (s *server) update(cfg config) error {
	data, err := downloadDatabase(cfg.edition, cfg.accountID, cfg.license)
	if err != nil {
		return err
	}
	reader, err := geoip2.OpenBytes(data)
	if err != nil {
		return fmt.Errorf("opening database: %w", err)
	}
	// The previous reader is not closed: in-flight lookups may still hold it.
	// It is backed by a byte slice, so the GC reclaims it.
	s.db.Store(reader)
	meta := reader.Metadata()
	slog.Info("database loaded", "edition", meta.DatabaseType, "build_epoch", meta.BuildEpoch, "size_bytes", len(data))
	return nil
}

var downloadClient = &http.Client{Timeout: 5 * time.Minute}

func downloadDatabase(edition, accountID, license string) ([]byte, error) {
	slog.Info("downloading database", "edition", edition)
	req, err := http.NewRequest(http.MethodGet, fmt.Sprintf(updateURLTemplate, edition), nil)
	if err != nil {
		return nil, err
	}
	req.SetBasicAuth(accountID, license)

	resp, err := downloadClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("downloading database: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("downloading database: %s: %s", resp.Status, strings.TrimSpace(string(body)))
	}

	gz, err := gzip.NewReader(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("decompressing database: %w", err)
	}
	defer gz.Close()

	data, err := io.ReadAll(gz)
	if err != nil {
		return nil, fmt.Errorf("reading database: %w", err)
	}
	return data, nil
}
