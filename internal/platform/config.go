package platform

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	Addr              string
	DatabaseURL       string
	PoolMax           int32
	Token             string
	RequestTimeoutMax time.Duration
	EmbeddingProvider string
	EmbeddingURL      string
	EmbeddingModel    string
	EmbeddingDims     int
	EmbeddingAPIKey   string
	EmbedConcurrency  int
	EmbedBatch        int
	WorkerEnabled     bool
	IndexParseWorkers int
	IndexJobs         int
	// Analytics statements running at once: the size of the separate read-only analytics pool.
	AnalyticsMaxConcurrent int
	AnalyticsTimeout       time.Duration
	// Production error scans (ADR 0004): run here when ProdErrorsEngine is "go". InternalURL is the supervising
	// platform server, whose gateway performs every provider read.
	ProdErrorsEngine  string
	InternalURL       string
	ProdScanWorkers   int
	ProdScanPoll      time.Duration
	OTLPEndpointIsSet bool
	// TrustedRoots (PLATFORM_TRUSTED_ROOTS, ":"-separated, real paths): the only directories code search and the
	// knowledge scan may read below, whatever a request names. Set by the supervising platform from its own
	// configuration (repositories root, data directory, user skills directory). Empty: those endpoints refuse.
	TrustedRoots     []string
	remoteAuthorized bool
	allowNonLoopback bool
}

// ModelID identifies an embedding space: vectors are only comparable within one model id.
func (c Config) ModelID() string {
	return fmt.Sprintf("%s/%s@%d", c.EmbeddingProvider, c.EmbeddingModel, c.EmbeddingDims)
}

// LoadConfig reads and validates the environment through getenv (os.Getenv in production).
func LoadConfig(getenv func(string) string) (Config, error) {
	str := func(k, def string) string {
		if v := getenv(k); v != "" {
			return v
		}
		return def
	}
	var errs []error
	num := func(k string, def, min, max int) int {
		v := getenv(k)
		if v == "" {
			return def
		}
		n, err := strconv.Atoi(v)
		if err != nil || n < min || n > max {
			errs = append(errs, fmt.Errorf("%s must be an integer in [%d, %d]", k, min, max))
			return def
		}
		return n
	}
	flag := func(k string, def bool) bool {
		switch getenv(k) {
		case "":
			return def
		case "true", "1":
			return true
		case "false", "0":
			return false
		}
		errs = append(errs, fmt.Errorf("%s must be true or false", k))
		return def
	}

	c := Config{
		Addr:                   str("PLATFORM_GO_ADDR", "127.0.0.1:4646"),
		DatabaseURL:            getenv("DATABASE_URL"),
		PoolMax:                int32(num("DATABASE_POOL_MAX", 4, 1, 16)),
		Token:                  getenv("RETRIEVAL_INTERNAL_TOKEN"),
		RequestTimeoutMax:      time.Duration(num("REQUEST_TIMEOUT_MAX_MS", 2000, 1, 60000)) * time.Millisecond,
		EmbeddingProvider:      str("EMBEDDING_PROVIDER", "ollama"),
		EmbeddingModel:         str("EMBEDDING_MODEL", "bge-m3"),
		EmbeddingDims:          num("EMBEDDING_DIMS", 1024, 1, 16000),
		EmbeddingAPIKey:        getenv("EMBEDDING_API_KEY"),
		EmbedConcurrency:       num("EMBEDDING_CONCURRENCY", 2, 1, 32),
		EmbedBatch:             num("EMBEDDING_BATCH", 16, 1, 256),
		WorkerEnabled:          flag("WORKER_ENABLED", true),
		IndexParseWorkers:      num("CODE_INDEX_PARSE_WORKERS", 0, 0, 64),
		IndexJobs:              num("CODE_INDEX_JOBS", 1, 1, 8),
		AnalyticsMaxConcurrent: num("ANALYTICS_MAX_CONCURRENT", 2, 1, 8),
		AnalyticsTimeout:       time.Duration(num("ANALYTICS_TIMEOUT_MS", 15000, 100, 120000)) * time.Millisecond,
		ProdErrorsEngine:       str("PROD_ERRORS_ENGINE", "typescript"),
		InternalURL:            getenv("PLATFORM_INTERNAL_URL"),
		ProdScanWorkers:        num("PROD_SCAN_WORKERS", 1, 1, 4),
		ProdScanPoll:           time.Duration(num("PROD_SCAN_POLL_MS", 60000, 1000, 600000)) * time.Millisecond,
		OTLPEndpointIsSet:      getenv("OTEL_EXPORTER_OTLP_ENDPOINT") != "",
		TrustedRoots:           trustedRoots(getenv("PLATFORM_TRUSTED_ROOTS")),
		remoteAuthorized:       getenv("EMBEDDING_REMOTE_AUTHORIZED") == "true",
		allowNonLoopback:       flag("PLATFORM_GO_ALLOW_NONLOOPBACK", false),
	}
	switch c.ProdErrorsEngine {
	case "typescript":
	case "go":
		// Next to the platform server the gateway is loopback. As its own container (PLATFORM_GO_ALLOW_NONLOOPBACK=true)
		// it reaches the server by service name on the private network; the bearer token still guards every call.
		if u, err := url.Parse(c.InternalURL); err != nil || u.Scheme != "http" || u.Hostname() == "" ||
			(!isLoopback(u.Hostname()) && !c.allowNonLoopback) {
			errs = append(errs, errors.New("PROD_ERRORS_ENGINE=go needs PLATFORM_INTERNAL_URL, a loopback http URL of the platform server (any host with PLATFORM_GO_ALLOW_NONLOOPBACK=true)"))
		}
	default:
		errs = append(errs, errors.New("PROD_ERRORS_ENGINE must be typescript or go"))
	}
	defaultURL := "http://127.0.0.1:11434"
	if c.EmbeddingProvider == "openai" {
		defaultURL = "https://api.openai.com"
	}
	c.EmbeddingURL = str("EMBEDDING_URL", defaultURL)

	if c.DatabaseURL == "" {
		errs = append(errs, errors.New("DATABASE_URL is required"))
	}
	if len(c.Token) < 32 {
		errs = append(errs, errors.New("RETRIEVAL_INTERNAL_TOKEN must be at least 32 characters"))
	}
	host, _, err := net.SplitHostPort(c.Addr)
	if err != nil {
		errs = append(errs, fmt.Errorf("PLATFORM_GO_ADDR is not host:port"))
	} else if !isLoopback(host) && !c.allowNonLoopback {
		errs = append(errs, errors.New("PLATFORM_GO_ADDR must be a loopback address unless PLATFORM_GO_ALLOW_NONLOOPBACK=true"))
	}
	if c.EmbeddingProvider != "ollama" && c.EmbeddingProvider != "openai" {
		errs = append(errs, errors.New("EMBEDDING_PROVIDER must be ollama or openai"))
	}
	u, err := url.Parse(c.EmbeddingURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		errs = append(errs, errors.New("EMBEDDING_URL must be an http(s) URL"))
	} else if (c.EmbeddingProvider == "openai" || !isLoopback(u.Hostname())) && !c.remoteAuthorized {
		errs = append(errs, errors.New("remote embedding requires EMBEDDING_REMOTE_AUTHORIZED=true"))
	}
	if c.EmbeddingProvider == "openai" && c.EmbeddingAPIKey == "" {
		errs = append(errs, errors.New("EMBEDDING_API_KEY is required for the openai provider"))
	}
	return c, errors.Join(errs...)
}

func isLoopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// trustedRoots parses PLATFORM_TRUSTED_ROOTS: absolute paths, cleaned. They are resolved when checked (Inside), so a
// root created after startup (e.g. ~/.claude/skills) is trusted as soon as it exists.
func trustedRoots(v string) []string {
	var out []string
	for _, p := range filepath.SplitList(v) {
		if filepath.IsAbs(p) && filepath.Clean(p) != "/" {
			out = append(out, filepath.Clean(p))
		}
	}
	return out
}

// Inside reports whether the real path p is one of roots or lies below one; each root is compared by its real path
// (its configured path when it does not exist).
func Inside(p string, roots []string) bool {
	for _, r := range roots {
		if real, err := filepath.EvalSymlinks(r); err == nil {
			r = real
		}
		if r == "/" {
			continue
		}
		if p == r || strings.HasPrefix(p, r+"/") {
			return true
		}
	}
	return false
}
