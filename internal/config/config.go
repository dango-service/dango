package config

import (
	"bufio"
	"flag"
	"os"
	"strconv"
	"strings"
)

// DefaultSecretKey is the fallback local passphrase when DANGO_SECRET_KEY is unset.
const DefaultSecretKey = "dango-default-local-encryption-key"

// Config holds runtime configuration options for the Dango daemon.
type Config struct {
	Port      int
	DBPath    string
	DataDir   string
	SecretKey string
	Debug     bool
	DevMode   bool
	BasePath  string
	Version   string
}

// NormalizeBasePath cleans a reverse-proxy subpath into "" or "/prefix" (no trailing slash).
func NormalizeBasePath(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" || s == "/" {
		return ""
	}
	if !strings.HasPrefix(s, "/") {
		s = "/" + s
	}
	s = strings.TrimRight(s, "/")
	if s == "" {
		return ""
	}
	return s
}

// Load loads configuration from command-line flags and environment variables.
func Load() *Config {
	loadDotEnv(".env")
	cfg := &Config{
		Port:      8787,
		DBPath:    "./dango.db",
		DataDir:   "./data",
		SecretKey: DefaultSecretKey,
		Debug:     false,
	}

	// Environment variable overrides
	if envPort := os.Getenv("DANGO_PORT"); envPort != "" {
		if p, err := strconv.Atoi(envPort); err == nil && p > 0 {
			cfg.Port = p
		}
	}
	if envDB := os.Getenv("DANGO_DB_PATH"); envDB != "" {
		cfg.DBPath = envDB
	}
	if envData := os.Getenv("DANGO_DATA_DIR"); envData != "" {
		cfg.DataDir = envData
	}
	if envSecret := os.Getenv("DANGO_SECRET_KEY"); envSecret != "" {
		cfg.SecretKey = envSecret
	}
	if envDebug := os.Getenv("DANGO_DEBUG"); envDebug == "1" || envDebug == "true" {
		cfg.Debug = true
	}
	if envDev := strings.ToLower(strings.TrimSpace(os.Getenv("DANGO_DEV_MODE"))); envDev == "1" || envDev == "true" {
		cfg.DevMode = true
	}
	if envBase := os.Getenv("DANGO_BASE_PATH"); envBase != "" {
		cfg.BasePath = NormalizeBasePath(envBase)
	}

	// Command-line flag overrides
	flag.IntVar(&cfg.Port, "port", cfg.Port, "HTTP server port")
	flag.StringVar(&cfg.DBPath, "db", cfg.DBPath, "Path to SQLite database file")
	flag.StringVar(&cfg.DataDir, "data", cfg.DataDir, "Path to data directory")
	flag.StringVar(&cfg.SecretKey, "secret-key", cfg.SecretKey, "Passphrase for AES-256 database encryption")
	flag.BoolVar(&cfg.Debug, "debug", cfg.Debug, "Enable debug mode logging")
	flag.BoolVar(&cfg.DevMode, "dev-mode", cfg.DevMode, "Allow personal API tokens to modify settings, routing, and integrations (development only)")
	flag.StringVar(&cfg.BasePath, "base-path", cfg.BasePath, "Optional URL subpath prefix for reverse proxies (e.g. /dango)")

	if !flag.Parsed() {
		flag.Parse()
	}
	cfg.BasePath = NormalizeBasePath(cfg.BasePath)

	return cfg
}

// loadDotEnv imports simple KEY=value pairs for local binary deployments.
// Variables already provided by the host or container always take precedence.
func loadDotEnv(path string) {
	file, err := os.Open(path)
	if err != nil {
		return
	}
	defer file.Close()

	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "export ") {
			line = strings.TrimSpace(strings.TrimPrefix(line, "export "))
		}
		key, value, ok := strings.Cut(line, "=")
		key, value = strings.TrimSpace(key), strings.TrimSpace(value)
		if !ok || key == "" {
			continue
		}
		if len(value) >= 2 && ((value[0] == '"' && value[len(value)-1] == '"') || (value[0] == '\'' && value[len(value)-1] == '\'')) {
			value = value[1 : len(value)-1]
		}
		if _, exists := os.LookupEnv(key); !exists {
			_ = os.Setenv(key, value)
		}
	}
}
