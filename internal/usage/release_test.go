package usage

import (
	"strings"
	"testing"
	"time"
)

// idleFigures are figures sampled at now with no activity since idleSince.
func idleFigures(idleSince, now time.Time) Figures {
	return Figures{SampledAt: now, IdleSince: idleSince, LastActivity: idleSince}
}

func TestParseRelease(t *testing.T) {
	for _, c := range []struct {
		name    string
		in      string
		want    bool
		wantErr bool
	}{
		{"empty is on", "", true, false},
		{"on", "On", true, false},
		{"off", "Off", false, false},
		{"spaces trimmed", " Off ", false, false},
		{"lower case on", "on", true, false},
		{"lower case off", "off", false, false},
		{"upper case off", "OFF", false, false},
		{"true is not a value", "true", false, true},
		{"false is not a value", "false", false, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, err := ParseRelease(c.in)
			if (err != nil) != c.wantErr || (err == nil && got != c.want) {
				t.Errorf("ParseRelease(%q) = %v, %v; want %v (error %v)", c.in, got, err, c.want, c.wantErr)
			}
		})
	}
}

func TestParseReleaseDelay(t *testing.T) {
	for _, c := range []struct {
		name    string
		in      string
		want    time.Duration
		wantErr bool
	}{
		{"empty is the default", "", 48 * time.Hour, false},
		{"4m", "4m", 4 * time.Minute, false},
		{"the minimum", "2m", 2 * time.Minute, false},
		{"the maximum", "720h", 720 * time.Hour, false},
		{"below the minimum", "1m", 0, true},
		{"above the maximum", "721h", 0, true},
		{"days are not a Go duration", "7d", 0, true},
		{"not a duration", "soon", 0, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, err := ParseReleaseDelay(c.in)
			if (err != nil) != c.wantErr || (err == nil && got != c.want) {
				t.Errorf("ParseReleaseDelay(%q) = %v, %v; want %v (error %v)", c.in, got, err, c.want, c.wantErr)
			}
		})
	}
}

func TestSettingsDelayAndLead(t *testing.T) {
	for _, c := range []struct {
		name            string
		s               Settings
		delay, wantLead time.Duration
	}{
		{"the default: a day before 48h", DefaultSettings(), 48 * time.Hour, 24 * time.Hour},
		{"e2e: 2 min before 4 min", Settings{Threshold: time.Minute, Release: true, ReleaseDelay: 4 * time.Minute}, 4 * time.Minute, 2 * time.Minute},
		{"the threshold bounds the delay", Settings{Threshold: 10 * time.Hour, Release: true, ReleaseDelay: 4 * time.Hour}, 10 * time.Hour, 5 * time.Hour},
		{"at most a day", Settings{Threshold: time.Hour, Release: true, ReleaseDelay: 720 * time.Hour}, 720 * time.Hour, 24 * time.Hour},
	} {
		t.Run(c.name, func(t *testing.T) {
			if d, l := c.s.Delay(), c.s.Lead(); d != c.delay || l != c.wantLead {
				t.Errorf("delay %s lead %s, want %s and %s", d, l, c.delay, c.wantLead)
			}
		})
	}
	if s := DefaultSettings(); !s.Release || s.Threshold != DefaultThreshold || s.ReleaseDelay != DefaultReleaseDelay {
		t.Errorf("DefaultSettings() = %+v, want release On, 4h, 48h", s)
	}
}

func TestDecide(t *testing.T) {
	s := Settings{Threshold: time.Minute, Release: true, ReleaseDelay: 4 * time.Minute} // lead 2m
	idle := t0
	warn := idle.Add(2 * time.Minute)
	due := idle.Add(4 * time.Minute)
	for _, c := range []struct {
		name        string
		f           Figures
		s           Settings
		c           Candidate
		now         time.Time
		wantAt      time.Time
		wantRelease bool
		wantWhy     string // a part of Why; "" with a schedule
	}{
		{
			name: "before the warning time: nothing",
			f:    idleFigures(idle, warn.Add(-time.Second)), s: s, now: warn.Add(-time.Second),
		},
		{
			name: "scheduled at the warning time for idleSince plus the delay",
			f:    idleFigures(idle, warn), s: s, now: warn, wantAt: due,
		},
		{
			name: "first published late: at least the lead from the first publication",
			f:    idleFigures(idle, due.Add(time.Minute)), s: s, now: due.Add(time.Minute),
			wantAt: due.Add(3 * time.Minute),
		},
		{
			name: "the lead is rounded up to the second",
			f:    idleFigures(idle, warn.Add(time.Second+time.Millisecond)), s: s, now: warn.Add(time.Second + time.Millisecond),
			wantAt: due.Add(2 * time.Second),
		},
		{
			name: "never earlier than the first publication plus the lead",
			f:    idleFigures(idle, warn.Add(time.Minute)), s: s, now: warn.Add(time.Minute),
			c:      Candidate{ReleaseAt: due.Add(time.Minute), PublishedAt: warn.Add(time.Minute)},
			wantAt: due.Add(time.Minute),
		},
		{
			name: "a lower delay never moves a published date earlier",
			f:    idleFigures(idle, warn.Add(time.Minute)), s: Settings{Threshold: time.Minute, Release: true, ReleaseDelay: 2 * time.Minute},
			now: warn.Add(time.Minute), c: Candidate{ReleaseAt: due, PublishedAt: warn},
			wantAt: due,
		},
		{
			name: "a higher delay moves it later",
			f:    idleFigures(idle, warn.Add(time.Minute)), s: Settings{Threshold: time.Minute, Release: true, ReleaseDelay: 10 * time.Minute},
			now: warn.Add(time.Minute), c: Candidate{ReleaseAt: due, PublishedAt: warn},
			wantAt: idle.Add(10 * time.Minute),
		},
		{
			name: "released on the stored date once it has passed",
			f:    idleFigures(idle, due), s: s, now: due,
			c:      Candidate{ReleaseAt: due, PublishedAt: warn},
			wantAt: due, wantRelease: true,
		},
		{
			name: "not on figures sampled before the stored date: activity since may be missing",
			f:    idleFigures(idle, due.Add(-time.Second)), s: s, now: due.Add(30 * time.Second),
			c:      Candidate{ReleaseAt: due, PublishedAt: warn},
			wantAt: due,
		},
		{
			name: "a stored date with no known first publication counts as published now: the lead applies",
			f:    idleFigures(idle, due), s: s, now: due,
			c:      Candidate{ReleaseAt: due},
			wantAt: due.Add(2 * time.Minute),
		},
		{
			name: "not before the stored date",
			f:    idleFigures(idle, due.Add(-time.Second)), s: s, now: due.Add(-time.Second),
			c:      Candidate{ReleaseAt: due, PublishedAt: warn},
			wantAt: due,
		},
		{
			name: "no release on a date this decision moves: only on a date read back",
			f:    idleFigures(idle, due.Add(time.Minute)), s: Settings{Threshold: time.Minute, Release: true, ReleaseDelay: 5 * time.Minute},
			now: due.Add(time.Minute), c: Candidate{ReleaseAt: due, PublishedAt: warn},
			wantAt: idle.Add(5 * time.Minute),
		},
		{
			name: "no release without a stored date, even long past the delay",
			f:    idleFigures(idle, due.Add(time.Hour)), s: s, now: due.Add(time.Hour),
			wantAt: due.Add(time.Hour + 2*time.Minute),
		},
		{
			name: "an active Lifetime is never scheduled",
			f:    idleFigures(idle, due), s: s, now: due,
			c:       Candidate{Exempt: "an active Lifetime reservation is never released for inactivity", ReleaseAt: due, PublishedAt: warn},
			wantWhy: "Lifetime",
		},
		{
			name: "release off: never",
			f:    idleFigures(idle, due), s: Settings{Threshold: time.Minute, ReleaseDelay: 4 * time.Minute}, now: due,
			c:       Candidate{ReleaseAt: due, PublishedAt: warn},
			wantWhy: "off",
		},
		{
			name: "unknown usage withdraws",
			f:    Figures{SampledAt: warn, IdleSince: idle, UnknownSince: warn.Add(time.Second)}, s: s, now: due,
			c:       Candidate{ReleaseAt: due, PublishedAt: warn},
			wantWhy: "unknown",
		},
		{
			name: "activity withdraws",
			f:    Figures{SampledAt: due, LastActivity: due}, s: s, now: due,
			c:       Candidate{ReleaseAt: due, PublishedAt: warn},
			wantWhy: "activity",
		},
		{
			name: "a timed expiry before the release date: no schedule",
			f:    idleFigures(idle, warn), s: s, now: warn,
			c:       Candidate{ExpiresAt: due.Add(-time.Second)},
			wantWhy: "expires",
		},
		{
			name: "a timed expiry at the release date: no schedule",
			f:    idleFigures(idle, warn), s: s, now: warn,
			c:       Candidate{ExpiresAt: due},
			wantWhy: "expires",
		},
		{
			name: "a timed expiry after the release date: scheduled",
			f:    idleFigures(idle, warn), s: s, now: warn,
			c:      Candidate{ExpiresAt: due.Add(time.Second)},
			wantAt: due,
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := c.f.Decide(c.s, c.c, c.now)
			if !d.ReleaseAt.Equal(c.wantAt) || d.Release != c.wantRelease {
				t.Errorf("Decide = releaseAt %s release %v (%q), want %s and %v", d.ReleaseAt, d.Release, d.Why, c.wantAt, c.wantRelease)
			}
			if c.wantWhy == "" && d.Why != "" {
				t.Errorf("Why = %q with a schedule, want none", d.Why)
			}
			if c.wantWhy != "" && !strings.Contains(d.Why, c.wantWhy) {
				t.Errorf("Why = %q, want it to say %q", d.Why, c.wantWhy)
			}
		})
	}
}
