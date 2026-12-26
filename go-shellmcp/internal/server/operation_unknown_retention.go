package server

import (
	"log"
	"math"
	"os"
	"strconv"
	"strings"
	"time"
)

// Evidence of an unknown outcome is kept for a person to inspect. Removing it is
// safe at any age: the journal's own filter refuses that operation forever.
const (
	unknownRetentionEnv     = "SHELLMCP_UNKNOWN_EVIDENCE_SECS"
	defaultUnknownRetention = 7 * 24 * time.Hour
)

// unknownRetentionFromEnv never adjusts a value silently: a wrong one is logged
// together with the period used instead.
func unknownRetentionFromEnv() time.Duration {
	raw := strings.TrimSpace(os.Getenv(unknownRetentionEnv))
	if raw == "" {
		return defaultUnknownRetention
	}
	seconds, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || seconds <= 0 || seconds > int64(math.MaxInt64/time.Second) {
		log.Printf("invalid %s=%q, want a positive number of seconds; using %s", unknownRetentionEnv, raw, defaultUnknownRetention)
		return defaultUnknownRetention
	}
	return time.Duration(seconds) * time.Second
}
