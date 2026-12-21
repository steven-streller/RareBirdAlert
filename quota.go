package main

import (
	"log/slog"
	"math"
	"time"

	"rarebirdalert/internal/aircraft"
	"rarebirdalert/internal/airports"
	"rarebirdalert/internal/config"
	"rarebirdalert/internal/obs"
	"rarebirdalert/internal/source"
)

// quota is the last known request limit of a source. The zero value means
// that the source did not report one.
type quota struct {
	limit     int
	remaining int
	resetAt   time.Time
}

// untilReset is an interval that never elapses before the quota starts over.
const untilReset = 365 * 24 * time.Hour

func (q quota) known(now time.Time) bool { return now.Before(q.resetAt) }

// interval spreads the remaining requests evenly over the time until the
// quota starts over. It is recalculated after every answer, so it also adapts
// to requests that others make on the same quota. 0 means no restriction.
func (q quota) interval(perRound int, now time.Time) time.Duration {
	if !q.known(now) {
		return 0
	}
	left := q.resetAt.Sub(now)
	rounds := float64(q.remaining) / float64(max(perRound, 1))
	if rounds < 1 {
		return untilReset
	}
	return time.Duration(math.Ceil(float64(left) / rounds))
}

// requestsPerRound is how many requests one regular poll of an ADS-B source
// takes: one per airport, plus the fleet by registration and by address.
func (a *app) requestsPerRound() int {
	n := len(a.cfg.Airports)
	var reg, hex bool
	for _, e := range a.cfg.Fleet.Aircraft {
		if e.Hex != "" {
			hex = true
		} else {
			reg = true
		}
	}
	if reg {
		n++
	}
	if hex {
		n++
	}
	return n
}

// paced reports whether a source is polled more slowly than configured, or
// can be expected to be, because of its quota.
func (a *app) paced(name string, now time.Time) bool {
	if name == source.NameOpenSky {
		return false
	}
	q := a.quotas[name]
	if q.limit == 0 {
		return false
	}
	return !q.known(now) || q.interval(a.requestsPerRound(), now) > a.cfg.PollInterval
}

// followFleet reports whether the fleet has to be looked up outside the
// regular polls, because one of its aircraft is flying.
func (a *app) followFleet(name string, now time.Time) bool {
	if name == source.NameOpenSky || now.Sub(a.lastFleet[name]) < fleetFollowInterval-time.Second {
		return false
	}
	q := a.quotas[name]
	if !q.known(now) || float64(q.remaining) <= fleetReserve*float64(q.limit) {
		return false
	}
	for _, t := range a.state.Fleet {
		if (t.InFlight || t.AirCount > 0) && now.Sub(t.Last.SeenAt) <= fleetFollowFor {
			return true
		}
	}
	return false
}

// updateQuota remembers what a source said about its limit and logs when that
// changes the pace.
func (a *app) updateQuota(name string, q *source.Quota, now time.Time) {
	if q == nil {
		delete(a.quotas, name)
		return
	}
	old := a.quotas[name]
	a.quotas[name] = quota{limit: q.Limit, remaining: q.Remaining, resetAt: now.Add(q.Reset)}
	if old.limit != q.Limit {
		obs.Log(a.log, slog.LevelInfo, obs.EventSourceQuota, "source has a request quota, polls are spread over it",
			slog.String("source", name),
			slog.Int("limit", q.Limit),
			slog.Int("remaining", q.Remaining),
			slog.Int64("reset_in_seconds", int64(q.Reset/time.Second)),
			slog.Int64("interval_seconds", int64(a.interval(name)/time.Second)))
	}
}

// near drops the aircraft outside the area of an airport. A wide query is for
// learning who they are; for everything else they do not matter.
func near(list []aircraft.Aircraft, ap config.Airport) []aircraft.Aircraft {
	out := make([]aircraft.Aircraft, 0, len(list))
	for _, ac := range list {
		if !ac.HasPos || airports.DistanceNM(ap.Lat, ap.Lon, ac.Lat, ac.Lon) <= ap.RadiusNM+areaMarginNM {
			out = append(out, ac)
		}
	}
	return out
}

// identityTTL is how long the identity of an aircraft is remembered.
const identityTTL = 24 * time.Hour

type identity struct {
	ac aircraft.Aircraft
	at time.Time
}

// identities remembers what the ADS-B sources said about aircraft. OpenSky
// delivers positions often but knows no types; the others know the types but
// may only be asked every few minutes.
type identities struct {
	known  map[string]identity
	pruned time.Time
}

func newIdentities() *identities { return &identities{known: map[string]identity{}} }

func (i *identities) learn(list []aircraft.Aircraft, now time.Time) {
	for _, ac := range list {
		if ac.Type != "" || ac.Reg != "" || ac.Military || ac.Interesting {
			i.known[ac.Hex] = identity{ac: ac, at: now}
		}
	}
	if now.Sub(i.pruned) < time.Hour {
		return
	}
	i.pruned = now
	for hex, id := range i.known {
		if now.Sub(id.at) > identityTTL {
			delete(i.known, hex)
		}
	}
}

// complete fills in what is known about the aircraft. Position and callsign
// are never taken from memory: both belong to a moment, not to the aircraft.
func (i *identities) complete(list []aircraft.Aircraft) []aircraft.Aircraft {
	for n := range list {
		ac := &list[n]
		id, ok := i.known[ac.Hex]
		if !ok {
			continue
		}
		for _, f := range []struct {
			dst *string
			v   string
		}{{&ac.Reg, id.ac.Reg}, {&ac.Type, id.ac.Type}, {&ac.Desc, id.ac.Desc}, {&ac.Operator, id.ac.Operator}} {
			if *f.dst == "" {
				*f.dst = f.v
			}
		}
		ac.Military = ac.Military || id.ac.Military
		ac.Interesting = ac.Interesting || id.ac.Interesting
	}
	return list
}
