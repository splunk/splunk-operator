// Copyright (c) 2018-2026 Splunk Inc. All rights reserved.

//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// 	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package logging

import (
	"context"
	_ "embed" // Required for the embedded sensitive-field catalog.
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"time"
)

type slogContextKey struct{}

// WithLogger returns a new context with the given slog.Logger attached.
func WithLogger(ctx context.Context, l *slog.Logger) context.Context {
	return context.WithValue(ctx, slogContextKey{}, l)
}

// FromContext extracts the slog.Logger from the context.
// Falls back to slog.Default() if none is set.
func FromContext(ctx context.Context) *slog.Logger {
	if l, ok := ctx.Value(slogContextKey{}).(*slog.Logger); ok {
		return l
	}
	return slog.Default()
}

const (
	EnvLogLevel     = "LOG_LEVEL"
	EnvLogFormat    = "LOG_FORMAT"
	EnvLogAddSource = "LOG_ADD_SOURCE"

	FormatJSON = "json"
	FormatText = "text"

	DefaultLogLevel  = slog.LevelInfo
	DefaultLogFormat = FormatJSON
)

// Config holds the logging configuration
type Config struct {
	Level     slog.Level
	Format    string
	AddSource bool
}

const redactedLogValue = "[REDACTED]"

//go:embed sensitive_fields.json
var sensitiveFieldPolicy []byte

var sensitiveFields = loadSensitiveFields()

// Existing log producers also use compound names such as admin_password.
var legacyLogKeyFragments = []string{
	"password",
	"token",
	"secret",
	"apikey",
	"api_key",
	"credential",
	"auth",
}

func loadSensitiveFields() map[string]struct{} {
	var policy struct {
		Version int      `json:"version"`
		Fields  []string `json:"fields"`
	}
	if err := json.Unmarshal(sensitiveFieldPolicy, &policy); err != nil {
		panic(fmt.Errorf("load embedded sensitive-field policy: %w", err))
	}
	if policy.Version != 1 || len(policy.Fields) == 0 {
		panic("invalid embedded sensitive-field policy version or fields")
	}

	fields := make(map[string]struct{}, len(policy.Fields))
	for _, field := range policy.Fields {
		if field == "" || field != strings.ToLower(field) || strings.ContainsAny(field, ". \t\r\n") {
			panic(fmt.Errorf("invalid sensitive-field policy key %q", field))
		}
		fields[field] = struct{}{}
	}
	return fields
}

// LoadConfig loads logging configuration from environment variables
// Environment variables take precedence over defaults
func LoadConfig() Config {
	cfg := Config{
		Level:     DefaultLogLevel,
		Format:    DefaultLogFormat,
		AddSource: false,
	}

	if level := os.Getenv(EnvLogLevel); level != "" {
		cfg.Level = LevelFromString(level)
	}

	if format := os.Getenv(EnvLogFormat); format != "" {
		cfg.Format = strings.ToLower(format)
	}

	if addSource := os.Getenv(EnvLogAddSource); addSource != "" {
		cfg.AddSource = strings.ToLower(addSource) == "true"
	}

	if cfg.Level == slog.LevelDebug && os.Getenv(EnvLogAddSource) == "" {
		cfg.AddSource = true
	}

	return cfg
}

// LoadConfigWithFlags loads configuration with command-line flag overrides
// Flags take precedence over environment variables
func LoadConfigWithFlags(levelFlag, formatFlag string, addSourceFlag *bool) Config {
	cfg := LoadConfig()

	if levelFlag != "" {
		cfg.Level = LevelFromString(levelFlag)
	}

	if formatFlag != "" {
		cfg.Format = strings.ToLower(formatFlag)
	}

	if addSourceFlag != nil {
		cfg.AddSource = *addSourceFlag
	}

	if cfg.Level == slog.LevelDebug && addSourceFlag == nil && os.Getenv(EnvLogAddSource) == "" {
		cfg.AddSource = true
	}

	return cfg
}

// NewHandler creates a new slog.Handler based on the configuration
func NewHandler(cfg Config) slog.Handler {
	return NewHandlerWithWriter(cfg, os.Stdout)
}

// NewHandlerWithWriter creates a new slog.Handler that writes to the specified writer
func NewHandlerWithWriter(cfg Config, w io.Writer) slog.Handler {
	opts := &slog.HandlerOptions{
		Level:       cfg.Level,
		AddSource:   cfg.AddSource,
		ReplaceAttr: redactSensitiveData,
	}

	if cfg.Format == FormatText {
		return slog.NewTextHandler(w, opts)
	}

	return slog.NewJSONHandler(w, opts)
}

func isSensitiveField(lowerKey string) bool {
	leaf := lowerKey[strings.LastIndexByte(lowerKey, '.')+1:]
	_, sensitive := sensitiveFields[leaf]
	return sensitive
}

// redactSensitiveData replaces sensitive field values with [REDACTED]
func redactSensitiveData(groups []string, a slog.Attr) slog.Attr {
	keyLower := strings.ToLower(a.Key)
	if isSensitiveField(keyLower) {
		return slog.String(a.Key, redactedLogValue)
	}
	for _, group := range groups {
		if isSensitiveField(strings.ToLower(group)) {
			return slog.String(a.Key, redactedLogValue)
		}
	}
	for _, sensitive := range legacyLogKeyFragments {
		if strings.Contains(keyLower, sensitive) {
			return slog.String(a.Key, redactedLogValue)
		}
	}

	if a.Key == slog.TimeKey {
		if t, ok := a.Value.Any().(time.Time); ok {
			return slog.String(slog.TimeKey, t.Format(time.RFC3339))
		}
	}

	return a
}

// SetupLogger initializes the global slog logger with the given configuration
// and optional attributes, then returns the configured logger
func SetupLogger(cfg Config, attrs ...slog.Attr) *slog.Logger {
	handler := NewHandler(cfg)
	logger := slog.New(handler)
	for _, attr := range attrs {
		logger = logger.With(attr)
	}
	slog.SetDefault(logger)
	return logger
}

// LevelFromString converts a string to slog.Level
func LevelFromString(s string) slog.Level {
	switch strings.ToLower(s) {
	case "debug":
		return slog.LevelDebug
	case "info":
		return slog.LevelInfo
	case "warn", "warning":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		if n, err := strconv.Atoi(s); err == nil {
			if level := slog.Level(n); level >= slog.LevelDebug && level <= slog.LevelError {
				return level
			}
		}
		return slog.LevelInfo
	}
}

// LevelToString converts slog.Level to string
func LevelToString(level slog.Level) string {
	switch level {
	case slog.LevelDebug:
		return "debug"
	case slog.LevelWarn:
		return "warn"
	case slog.LevelError:
		return "error"
	default:
		return "info"
	}
}
