package server

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

const defaultIdempotencyTTL = 60 * time.Second

type idempotencyEntry struct {
	jobID     string
	createdAt time.Time
	expiresAt time.Time
}

// idempotencyCache prevents duplicate render/post-edit/compile jobs when a client retries
// an identical POST request within a short window (e.g. after a proxy disconnect / IncompleteRead).
type idempotencyCache struct {
	mu      sync.Mutex
	ttl     time.Duration
	entries map[string]idempotencyEntry
}

func newIdempotencyCache(ttl time.Duration) *idempotencyCache {
	if ttl <= 0 {
		ttl = defaultIdempotencyTTL
	}
	return &idempotencyCache{
		ttl:     ttl,
		entries: make(map[string]idempotencyEntry),
	}
}

func canonicalBodyHash(raw []byte) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return "empty"
	}
	// Canonicalize JSON when valid so key-order / whitespace differences in identical payloads still match.
	var v interface{}
	if json.Unmarshal([]byte(trimmed), &v) == nil {
		if norm, err := json.Marshal(v); err == nil {
			sum := sha256.Sum256(norm)
			return hex.EncodeToString(sum[:])
		}
	}
	sum := sha256.Sum256([]byte(trimmed))
	return hex.EncodeToString(sum[:])
}

func buildIdempotencyKey(principalID, method, path, headerKey string, rawBody []byte) string {
	if k := strings.TrimSpace(headerKey); k != "" {
		return principalID + "|" + method + "|" + path + "|hdr:" + k
	}
	return principalID + "|" + method + "|" + path + "|sha256:" + canonicalBodyHash(rawBody)
}

func (c *idempotencyCache) get(key string) (string, bool) {
	if c == nil || key == "" {
		return "", false
	}
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	ent, ok := c.entries[key]
	if !ok {
		return "", false
	}
	if now.After(ent.expiresAt) {
		delete(c.entries, key)
		return "", false
	}
	return ent.jobID, true
}

func (c *idempotencyCache) set(key, jobID string) {
	if c == nil || key == "" || jobID == "" {
		return
	}
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	// Prune expired entries periodically so cache stays bounded
	if len(c.entries) >= 128 {
		for k, v := range c.entries {
			if now.After(v.expiresAt) {
				delete(c.entries, k)
			}
		}
	}
	c.entries[key] = idempotencyEntry{
		jobID:     jobID,
		createdAt: now,
		expiresAt: now.Add(c.ttl),
	}
}

func (c *idempotencyCache) remove(key string) {
	if c == nil || key == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.entries, key)
}

// readRequestBodyLimited reads up to maxBytes cleanly for idempotent JSON POST handlers.
func readRequestBodyLimited(w http.ResponseWriter, r *http.Request, maxBytes int64) ([]byte, error) {
	if maxBytes <= 0 {
		maxBytes = 2 << 20 // 2 MiB
	}
	return io.ReadAll(http.MaxBytesReader(w, r.Body, maxBytes))
}
