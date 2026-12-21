package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"rarebirdalert/internal/aircraft"
)

func TestQuotaInterval(t *testing.T) {
	now := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
	day := now.Add(24 * time.Hour)
	for _, tc := range []struct {
		name string
		q    quota
		want time.Duration
	}{
		{"unknown", quota{}, 0},
		{"window over", quota{500, 0, now}, 0},
		{"full day", quota{500, 500, day}, 345600 * time.Millisecond},
		{"exhausted", quota{500, 0, day}, untilReset},
		{"less than one round", quota{500, 1, day}, untilReset},
	} {
		if got := tc.q.interval(2, now); got != tc.want {
			t.Errorf("%s: %s, want %s", tc.name, got, tc.want)
		}
	}
}

// quotaServer answers like adsb.lol with its daily quota.
type quotaServer struct {
	now     func() time.Time
	limit   int
	used    int
	refused int
	day     int
	points  []time.Time
	paths   []string
	fleet   func(now time.Time) string
}

func (s *quotaServer) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	now := s.now().UTC()
	if now.YearDay() != s.day {
		s.day, s.used = now.YearDay(), 0
	}
	if s.used >= s.limit {
		s.refused++
		w.WriteHeader(429)
		return
	}
	s.used++
	reset := now.Truncate(24 * time.Hour).Add(24 * time.Hour).Sub(now)
	w.Header().Set("x-ratelimit-limit", fmt.Sprintf("%d, %d;w=86400", s.limit, s.limit))
	w.Header().Set("x-ratelimit-remaining", strconv.Itoa(s.limit-s.used))
	w.Header().Set("x-ratelimit-reset", strconv.Itoa(int(reset/time.Second)))
	s.paths = append(s.paths, req.URL.Path)
	ac := ""
	if strings.HasPrefix(req.URL.Path, "/v2/point/") {
		s.points = append(s.points, now)
	} else if s.fleet != nil {
		ac = s.fleet(now)
	}
	fmt.Fprintf(w, `{"ac":[%s],"msg":"No error","now":%d}`, ac, now.UnixMilli())
}

func newQuotaRig(t *testing.T, start time.Time, limit int) (*rig, *quotaServer) {
	t.Helper()
	gap := requestGap
	requestGap = 0
	r := newRig(t)
	r.now = start
	s := &quotaServer{now: func() time.Time { return r.now }, limit: limit}
	srv := httptest.NewServer(s)
	t.Cleanup(func() { srv.Close(); requestGap = gap })
	r.set.ADSBLolURL = srv.URL
	cfg := strings.Replace(fleetConfig, "airports:", "poll_interval: 30s\nairports:", 1)
	if err := os.WriteFile(r.set.ConfigPath, []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	r.start()
	return r, s
}

func (r *rig) run(d time.Duration) {
	for end := r.now.Add(d); r.now.Before(end); r.now = r.now.Add(30 * time.Second) {
		r.app.cycle(r.t.Context())
	}
}

func TestQuotaLastsTheWholeDay(t *testing.T) {
	r, s := newQuotaRig(t, time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC), 500)
	r.run(24*time.Hour - time.Minute)
	if s.refused != 0 {
		t.Errorf("%d requests refused", s.refused)
	}
	if s.used < 400 {
		t.Errorf("only %d of 500 requests used", s.used)
	}
	for i := 1; i < len(s.points); i++ {
		if gap := s.points[i].Sub(s.points[i-1]); gap > 8*time.Minute {
			t.Errorf("no airport poll for %s from %s on", gap, s.points[i-1].Format("15:04:05"))
		}
	}
	if !strings.HasSuffix(s.paths[0], "/12") && !strings.HasSuffix(s.paths[2], "/100") {
		t.Errorf("a paced source must be asked for a wide area: %v", s.paths[:3])
	}
	if !strings.Contains(r.logs.String(), `"event":"source.quota"`) {
		t.Error("the quota must be logged")
	}
}

func TestExhaustedQuotaWaitsForTheReset(t *testing.T) {
	r, s := newQuotaRig(t, time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC), 2)
	r.run(11 * time.Hour)
	if s.used != 2 || s.refused != 0 {
		t.Fatalf("used %d, refused %d; want one round and then silence", s.used, s.refused)
	}
	r.run(62 * time.Minute)
	if len(s.points) != 2 {
		t.Errorf("%d airport polls, want a second one after the reset", len(s.points))
	}
}

func TestFleetIsFollowedWhileFlying(t *testing.T) {
	start := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	r, s := newQuotaRig(t, start, 500)
	takeoff, landing := start.Add(20*time.Minute), start.Add(65*time.Minute)
	s.fleet = func(now time.Time) string {
		alt, gs := `2400`, 100
		switch {
		case now.Before(takeoff) || now.After(landing.Add(5*time.Minute)):
			return ""
		case now.After(landing):
			alt, gs = `"ground"`, 5
		}
		return fmt.Sprintf(`{"hex":"3d1a2b","r":"D-EZIP","t":"P28A","alt_baro":%s,"gs":%d,"lat":52.6882,"lon":10.1131,"seen_pos":0.4}`, alt, gs)
	}
	r.run(3 * time.Hour)
	logs := r.logs.String()
	for _, want := range []string{`"event":"flight.started"`, `"event":"flight.ended"`, `"outcome":"landed"`} {
		if !strings.Contains(logs, want) {
			t.Errorf("%s missing", want)
		}
	}
	if s.refused != 0 {
		t.Errorf("%d requests refused", s.refused)
	}
	before := len(s.paths)
	r.run(time.Hour)
	if n := len(s.paths) - before; n > 40 {
		t.Errorf("%d requests in an hour without a flight", n)
	}
}

func TestIdentityIsRememberedAndPositionIsNot(t *testing.T) {
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	ids := newIdentities()
	ids.learn([]aircraft.Aircraft{{Hex: "3c6444", Reg: "F-GSTA", Type: "A3ST", Callsign: "BGA1", HasPos: true, Lat: 50, Interesting: true}}, now)
	got := ids.complete([]aircraft.Aircraft{{Hex: "3c6444", HasPos: true, Lat: 53}, {Hex: "4ac9c4"}})
	if a := got[0]; a.Type != "A3ST" || a.Reg != "F-GSTA" || !a.Interesting || a.Lat != 53 || a.Callsign != "" {
		t.Errorf("completed = %+v", a)
	}
	if got[1].Type != "" {
		t.Errorf("unknown aircraft got a type: %+v", got[1])
	}
	ids.learn(nil, now.Add(25*time.Hour))
	if len(ids.known) != 0 {
		t.Error("identities must expire")
	}
}

// A Beluga is seen far out by one wide poll of adsb.lol. Its approach happens
// between two polls, with OpenSky, which knows no types, as the only witness.
func TestTypeFromWidePollMatchesOpenSkyApproach(t *testing.T) {
	r, s := newQuotaRig(t, time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC), 120)
	approach := false
	sky := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if !approach {
			fmt.Fprintf(w, `{"time":%d,"states":[]}`, r.now.Unix())
			return
		}
		fmt.Fprintf(w, `{"time":%d,"states":[["3c6444","XYZ1    ","France",%d,%d,8.70,53.0468,600,false,75,90,-4,null,600,null,false,0]]}`,
			r.now.Unix(), r.now.Unix(), r.now.Unix())
	}))
	defer sky.Close()
	wide := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if !strings.HasSuffix(req.URL.Path, "/100") {
			s.ServeHTTP(w, req)
			return
		}
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		for k, v := range rec.Header() {
			w.Header()[k] = v
		}
		fmt.Fprintf(w, `{"ac":[{"hex":"3c6444","r":"F-GSTA","t":"A3ST","alt_baro":20000,"lat":52.0,"lon":8.7,"seen_pos":0.5}],"now":%d}`, r.now.UnixMilli())
	}))
	defer wide.Close()
	r.set.ADSBLolURL, r.set.OpenSkyURL = wide.URL, sky.URL
	cfg := "poll_interval: 30s\nopensky_interval: 30s\n" + strings.Replace(rigConfig, "[adsb.lol]", "[adsb.lol, opensky]", 1)
	if err := os.WriteFile(r.set.ConfigPath, []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	r.start()

	r.run(10 * time.Minute)
	if len(r.pushes) != 0 {
		t.Fatalf("an aircraft 60 NM away must not cause a push: %v", r.pushes)
	}
	polls := len(s.points)
	approach = true
	r.run(time.Minute)
	if len(s.points) != polls {
		t.Fatal("the approach must fall between two polls of adsb.lol")
	}
	if len(r.pushes) != 1 || !strings.Contains(fmt.Sprint(r.pushes[0].fields), "F-GSTA") {
		t.Fatalf("pushes = %v", r.pushes)
	}
}
