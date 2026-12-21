package source

import (
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Quota is what an API said about its request limit along with an answer.
type Quota struct {
	Limit     int           // requests per window, 0 if not said
	Remaining int           // requests left in the window
	Reset     time.Duration // time until the window starts over
}

// maxQuotaReset bounds the reset time. Some APIs send a Unix timestamp in the
// same header; that is not a duration and must not stop the polls for years.
const maxQuotaReset = 48 * time.Hour

// parseQuota reads the X-RateLimit headers. adsb.lol sends, for example,
//
//	x-ratelimit-limit: 500, 500;w=86400
//	x-ratelimit-remaining: 499
//	x-ratelimit-reset: 47212
//
// It returns nil if they are missing or make no sense.
func parseQuota(h http.Header) *Quota {
	remaining, err := strconv.Atoi(strings.TrimSpace(h.Get("X-RateLimit-Remaining")))
	if err != nil || remaining < 0 {
		return nil
	}
	secs, err := strconv.Atoi(strings.TrimSpace(h.Get("X-RateLimit-Reset")))
	if err != nil || secs <= 0 || secs > int(maxQuotaReset/time.Second) {
		return nil
	}
	first, _, _ := strings.Cut(h.Get("X-RateLimit-Limit"), ",")
	limit, _ := strconv.Atoi(strings.TrimSpace(first))
	return &Quota{Limit: max(limit, 0), Remaining: remaining, Reset: time.Duration(secs) * time.Second}
}
